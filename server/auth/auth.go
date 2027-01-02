package auth

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/buraksezer/olric"
	"github.com/daptin/daptin/server/database"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/jwt"
	"github.com/daptin/daptin/server/statementbuilder"
	"github.com/doug-martin/goqu/v9"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v4"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	log "github.com/sirupsen/logrus"
	"golang.org/x/crypto/bcrypt"
	"net/http"
	"strconv"
)

const AuthVersionClaim = "auth_version"
const AuthVersionColumn = "auth_version"

type AuthPermission int64

const None AuthPermission = iota

const (
	GuestPeek AuthPermission = 1 << iota
	GuestRead
	GuestCreate
	GuestUpdate
	GuestDelete
	GuestExecute
	GuestRefer
	UserPeek
	UserRead
	UserCreate
	UserUpdate
	UserDelete
	UserExecute
	UserRefer
	GroupPeek
	GroupRead
	GroupCreate
	GroupUpdate
	GroupDelete
	GroupExecute
	GroupRefer
)

const x = GroupPeek | GroupRefer

const (
	GuestCRUD = GuestPeek | GuestRead | GuestCreate | GuestUpdate | GuestDelete | GuestRefer
	UserCRUD  = UserPeek | UserRead | UserCreate | UserUpdate | UserDelete | UserRefer
	GroupCRUD = GroupPeek | GroupRead | GroupCreate | GroupUpdate | GroupDelete | GroupRefer
)

const (
	DEFAULT_PERMISSION               = GuestPeek | GuestExecute | UserRead | UserExecute | GroupRead | GroupExecute
	DEFAULT_PERMISSION_WHEN_NO_ADMIN = GuestCRUD | GuestExecute | UserCRUD | UserExecute | GroupCRUD | GroupExecute
	ALLOW_ALL_PERMISSIONS            = GuestCRUD | GuestExecute | UserCRUD | UserExecute | GroupCRUD | GroupExecute
)

func (a AuthPermission) String() string {
	return fmt.Sprintf("%d", a)
}

type AuthMiddleware struct {
	db database.DatabaseConnection
}

func NewAuthMiddlewareBuilder(db database.DatabaseConnection) *AuthMiddleware {
	return &AuthMiddleware{db: db}
}

var jwtMiddleware *jwtmiddleware.JWTMiddleware

func InitJwtMiddleware(secret []byte, issuer string, db *olric.EmbeddedClient) {
	if jwtmiddleware.TokenCache == nil {
		jwtmiddleware.TokenCache, _ = db.NewDMap("token-cache")
	}
	jwtMiddleware = jwtmiddleware.New(jwtmiddleware.Options{
		ValidationKeyGetter: func(token *jwt.Token) (interface{}, error) {
			return secret, nil
		},
		Issuer: issuer,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err string) {
			//log.Printf("Guest request [%v]: %v", err, r.Header)
		},
		Debug: false,
		// When set, the middleware verifies that tokens are signed with the specific signing algorithm
		// If the signing method is not constant the ValidationKeyGetter callback can be used to implement additional checks
		// Important to avoid security issues described here: https://auth0.com/blog/2015/03/31/critical-vulnerabilities-in-json-web-token-libraries/
		SigningMethod: jwt.SigningMethodHS256,
		UserProperty:  "user",
		Extractor: jwtmiddleware.FromFirst(
			jwtmiddleware.FromAuthHeader,
			jwtmiddleware.FromParameter("token"),
			func(r *http.Request) (string, error) {
				cookie, e := r.Cookie("token")
				if cookie == nil {
					return "", nil
				}
				return cookie.Value, e
			},
		),
	})
}

func StartsWith(bigStr string, smallString string) bool {
	if len(bigStr) < len(smallString) {
		return false
	}

	if bigStr[0:len(smallString)] == smallString {
		return true
	}

	return false

}

func (a *AuthMiddleware) basicSessionIdentity(req *http.Request) (daptinid.DaptinReferenceId, int64, error) {
	username, password, ok := req.BasicAuth()
	if !ok {
		return daptinid.NullReferenceId, 0, errors.New("Basic credentials missing")
	}

	query, args, err := basicAccountQuery.Where(goqu.Ex{"email": username}).ToSQL()
	if err != nil {
		return daptinid.NullReferenceId, 0, err
	}
	var hash sql.NullString
	var refBytes []byte
	var version int64
	if err := a.db.QueryRow(query, args...).Scan(&hash, &refBytes, &version); err != nil {
		return daptinid.NullReferenceId, 0, err
	}
	ref, err := uuid.FromBytes(refBytes)
	if err != nil || ref == uuid.Nil || version < 1 || !hash.Valid || !BcryptCheckStringHash(password, hash.String) {
		return daptinid.NullReferenceId, 0, errors.New("invalid Basic credentials")
	}
	return daptinid.DaptinReferenceId(ref), version, nil
}

func BcryptCheckStringHash(newString, hash string) bool {
	err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(newString))
	return err == nil
}

func AuthVersionFromValue(value interface{}) (int64, bool) {
	switch v := value.(type) {
	case int:
		return int64(v), true
	case int8:
		return int64(v), true
	case int16:
		return int64(v), true
	case int32:
		return int64(v), true
	case int64:
		return v, true
	case uint:
		return int64(v), true
	case uint8:
		return int64(v), true
	case uint16:
		return int64(v), true
	case uint32:
		return int64(v), true
	case uint64:
		return int64(v), true
	case float32:
		return int64(v), true
	case float64:
		return int64(v), true
	case string:
		if v == "" {
			return 0, false
		}
		parsed, err := strconv.ParseInt(v, 10, 64)
		return parsed, err == nil
	default:
		return 0, false
	}
}

func AuthVersionOrDefault(value interface{}) int64 {
	if authVersion, ok := AuthVersionFromValue(value); ok && authVersion > 0 {
		return authVersion
	}
	return 1
}

func AuthVersionFromJWTToken(token *jwt.Token) (int64, error) {
	claims, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		return 0, errors.New("JWT claims missing")
	}

	tokenAuthVersion, ok := AuthVersionFromValue(claims[AuthVersionClaim])
	if !ok || tokenAuthVersion < 1 {
		return 0, errors.New("JWT auth_version claim missing")
	}

	return tokenAuthVersion, nil
}

func ValidateJWTAuthVersion(token *jwt.Token, sessionUser *SessionUser) error {
	if sessionUser == nil {
		return errors.New("session user missing")
	}

	tokenAuthVersion, err := AuthVersionFromJWTToken(token)
	if err != nil {
		return err
	}
	if tokenAuthVersion != sessionUser.AuthVersion {
		return fmt.Errorf("stale JWT auth_version for session user")
	}

	return nil
}

func CheckErr(err error, message ...interface{}) {
	if err != nil {
		fmtString := message[0].(string)
		args := make([]interface{}, 0)
		if len(message) > 1 {
			args = message[1:]
		}
		args = append(args, err)
		log.Errorf(fmtString+": %v", args...)
	}
}

const membershipTable = "user_account_user_account_id_has_usergroup_usergroup_id"

var groupPermissionColumns = []interface{}{
	goqu.I("ug.reference_id").As("groupreferenceid"),
	goqu.I("uug.reference_id").As("relationreferenceid"),
	goqu.I("uug.permission"),
}

var UserGroupSelectQuery, sessionAccountQuery, basicAccountQuery = buildAuthQueries()

func buildAuthQueries() (groups, session, basic *goqu.SelectDataset) {
	builder := statementbuilder.Squirrel
	groupTable := goqu.T("usergroup").As("ug")
	membership := goqu.T(membershipTable).As("uug")
	groupJoin := goqu.On(goqu.Ex{"uug.usergroup_id": goqu.I("ug.id")})
	groups = builder.Select(groupPermissionColumns...).Prepared(true).
		From(groupTable).Join(membership, groupJoin)

	// A left join preserves accounts without memberships. The version predicate
	// lets the database reject stale sessions before loading any grants.
	session = builder.Select(goqu.I("u.id")).SelectAppend(groupPermissionColumns...).Prepared(true).
		From(goqu.T("user_account").As("u")).
		LeftJoin(membership, goqu.On(goqu.Ex{"uug.user_account_id": goqu.I("u.id")})).
		LeftJoin(groupTable, groupJoin)
	basic = builder.Select("password", "reference_id", AuthVersionColumn).Prepared(true).From("user_account")
	return groups, session, basic
}

func PrepareAuthQueries() {
	UserGroupSelectQuery, sessionAccountQuery, basicAccountQuery = buildAuthQueries()
}

// LoadUserGroups reads the persisted grants for an authenticated account.
func LoadUserGroups(queryer sqlx.Queryer, id int64, ref daptinid.DaptinReferenceId) (GroupPermissionList, error) {
	query, args, err := UserGroupSelectQuery.Where(goqu.Ex{"uug.user_account_id": id}).ToSQL()
	if err != nil {
		return nil, err
	}
	var groups GroupPermissionList
	if err := sqlx.Select(queryer, &groups, query, args...); err != nil {
		return nil, err
	}
	for i := range groups {
		groups[i].ObjectReferenceId = ref
	}
	return groups, nil
}

func loadSessionUser(db database.DatabaseConnection, ref daptinid.DaptinReferenceId, version int64) (*SessionUser, error) {
	return readSessionUser(db, sessionAccountQuery.Where(goqu.Ex{
		"u.reference_id": ref[:], "u." + AuthVersionColumn: version,
	}), ref, version)
}

// LoadPersistedUser reloads the active account and its current groups in one
// lookup. Callers already have an authenticated account reference.
func LoadPersistedUser(queryer sqlx.Queryer, ref daptinid.DaptinReferenceId) (*SessionUser, error) {
	return readSessionUser(queryer, sessionAccountQuery.Where(goqu.Ex{"u.reference_id": ref[:]}), ref, 0)
}

func readSessionUser(queryer sqlx.Queryer, account *goqu.SelectDataset, ref daptinid.DaptinReferenceId, version int64) (*SessionUser, error) {
	query, args, err := account.ToSQL()
	if err != nil {
		return nil, err
	}
	rows, err := queryer.Queryx(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	user := &SessionUser{UserReferenceId: ref, AuthVersion: version}
	var groupRef, relationRef sql.RawBytes
	var permission sql.NullInt64
	for rows.Next() {
		if err := rows.Scan(&user.UserId, &groupRef, &relationRef, &permission); err != nil {
			return nil, err
		}
		if groupRef == nil {
			continue
		}
		group, groupErr := uuid.FromBytes(groupRef)
		relation, relationErr := uuid.FromBytes(relationRef)
		if groupErr != nil || relationErr != nil || !permission.Valid {
			return nil, errors.New("invalid authenticated account membership")
		}
		user.Groups = append(user.Groups, GroupPermission{
			GroupReferenceId:    daptinid.DaptinReferenceId(group),
			ObjectReferenceId:   ref,
			RelationReferenceId: daptinid.DaptinReferenceId(relation),
			Permission:          AuthPermission(permission.Int64),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if user.UserId <= 0 {
		return nil, sql.ErrNoRows
	}
	return user, nil
}

func (a *AuthMiddleware) AuthCheckMiddlewareWithHttp(req *http.Request, writer http.ResponseWriter,
	doBasicAuthCheck bool) (okToContinue, abortRequest bool, returnRequest *http.Request) {

	if StartsWith(req.RequestURI, "/static") || StartsWith(req.RequestURI, "/favicon.ico") {
		return true, false, req
	}

	token, err := jwtMiddleware.CheckJWT(writer, req)
	var ref daptinid.DaptinReferenceId
	var version int64
	switch {
	case err != nil:
		if !doBasicAuthCheck {
			return true, false, req
		}
		ref, version, err = a.basicSessionIdentity(req)
		if err != nil {
			return false, false, req
		}
	case token == nil:
		ctx := context.WithValue(req.Context(), "user_id", "")
		ctx = context.WithValue(ctx, "usergroup_id", []GroupPermission{})
		return true, false, req.WithContext(ctx)
	default:
		version, err = AuthVersionFromJWTToken(token)
		if err != nil {
			return false, false, req
		}
		subject, _ := token.Claims.(jwt.MapClaims)["sub"].(string)
		id, err := uuid.Parse(subject)
		if err != nil || id == uuid.Nil {
			return false, false, req
		}
		ref = daptinid.DaptinReferenceId(id)
	}

	user, err := loadSessionUser(a.db, ref, version)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			log.Warnf("Failed to load authenticated account: %v", err)
		}
		return false, false, req
	}
	return true, false, req.WithContext(context.WithValue(req.Context(), "user", user))
}

func (a *AuthMiddleware) AuthCheckMiddleware(c *gin.Context) {

	ok, abort, newRequest := a.AuthCheckMiddlewareWithHttp(c.Request, c.Writer, false)
	if abort {
		c.Abort()
	} else if ok {
		c.Request = newRequest
		c.Next()
	} else {
		c.AbortWithStatus(401)
	}

}

type SessionUser struct {
	UserId          int64
	UserReferenceId daptinid.DaptinReferenceId
	Groups          GroupPermissionList
	AuthVersion     int64
}

func (s SessionUser) MarshalBinary() ([]byte, error) {
	var data []byte

	userIdData := make([]byte, 8)
	binary.LittleEndian.PutUint64(userIdData, uint64(s.UserId))
	data = append(data, userIdData...)

	userRefData, _ := s.UserReferenceId.MarshalBinary()
	data = append(data, userRefData...)

	for _, group := range s.Groups {
		groupData, _ := group.MarshalBinary()
		data = append(data, groupData...)
	}

	authVersionData := make([]byte, 8)
	binary.LittleEndian.PutUint64(authVersionData, uint64(AuthVersionOrDefault(s.AuthVersion)))
	data = append(data, authVersionData...)

	return data, nil
}

func (s *SessionUser) UnmarshalBinary(data []byte) error {
	if len(data) < 24 { // 8 bytes + 16 bytes
		return errors.New("insufficient data for SessionUser")
	}

	s.UserId = int64(binary.LittleEndian.Uint64(data[:8]))
	err := s.UserReferenceId.UnmarshalBinary(data[8:24])
	if err != nil {
		return err
	}

	groupEnd := len(data)
	remainder := len(data) - 24
	if remainder%56 == 8 {
		groupEnd = len(data) - 8
		s.AuthVersion = int64(binary.LittleEndian.Uint64(data[groupEnd:]))
	} else {
		s.AuthVersion = 1
	}

	position := 24
	for position < groupEnd {
		if groupEnd-position < 56 {
			return errors.New("invalid SessionUser group data")
		}
		var group GroupPermission
		if err := group.UnmarshalBinary(data[position:]); err != nil {
			return err
		}
		s.Groups = append(s.Groups, group)
		position += 56 // size of one GroupPermission block
	}
	return nil
}

type GroupPermission struct {
	GroupReferenceId    daptinid.DaptinReferenceId `db:"groupreferenceid"`
	ObjectReferenceId   daptinid.DaptinReferenceId `db:"objectreferenceid"`
	RelationReferenceId daptinid.DaptinReferenceId `db:"relationreferenceid"`
	Permission          AuthPermission
}

type GroupPermissionList []GroupPermission

func (g GroupPermissionList) MarshalBinary() (data []byte, err error) {
	var buf bytes.Buffer
	for _, gp := range g {
		buf.Write(gp.GroupReferenceId[:])
		buf.Write(gp.ObjectReferenceId[:])
		buf.Write(gp.RelationReferenceId[:])
		if err := binary.Write(&buf, binary.LittleEndian, gp.Permission); err != nil {
			return nil, err
		}
	}
	return buf.Bytes(), nil
}

func (g *GroupPermissionList) UnmarshalBinary(data []byte) error {
	const size = 16 + 16 + 16 + 8 // Size of three DaptinReferenceIds and one AuthPermission
	if len(data)%size != 0 {
		return errors.New("invalid data length")
	}

	count := len(data) / size
	*g = make([]GroupPermission, count)
	for i := 0; i < count; i++ {
		offset := i * size
		(*g)[i].GroupReferenceId = *(*daptinid.DaptinReferenceId)(data[offset : offset+16])
		offset += 16
		(*g)[i].ObjectReferenceId = *(*daptinid.DaptinReferenceId)(data[offset : offset+16])
		offset += 16
		(*g)[i].RelationReferenceId = *(*daptinid.DaptinReferenceId)(data[offset : offset+16])
		offset += 16
		(*g)[i].Permission = AuthPermission(binary.LittleEndian.Uint64(data[offset : offset+8]))
	}
	return nil
}

const AuthGroupBinaryRepresentationSize = (3 * 16) + 8

func (g *GroupPermission) UnmarshalBinary(data []byte) error {
	if len(data) < (AuthGroupBinaryRepresentationSize) {
		return fmt.Errorf("insufficient data: expected at least %d bytes, got %d bytes", 3*16+8, len(data))
	}

	// Unmarshal UUIDs
	g.GroupReferenceId = daptinid.DaptinReferenceId(data[0:16])
	g.ObjectReferenceId = daptinid.DaptinReferenceId(data[16:32])
	g.RelationReferenceId = daptinid.DaptinReferenceId(data[32:48])

	// Unmarshal AuthPermission
	g.Permission = AuthPermission(binary.LittleEndian.Uint64(data[48:56]))

	return nil
}

func (g GroupPermission) MarshalBinary() ([]byte, error) {
	//TODO implement me
	// Create a byte slice of size 3*16 (for 3 UUIDs each of 16 bytes) + 8 for the int64 AuthPermission value
	var data = make([]byte, AuthGroupBinaryRepresentationSize)

	// Copy each UUID to the byte slice
	copy(data[0:16], g.GroupReferenceId[:])
	copy(data[16:32], g.ObjectReferenceId[:])
	copy(data[32:48], g.RelationReferenceId[:])

	// Convert AuthPermission to bytes and copy to the byte slice
	binary.LittleEndian.PutUint64(data[48:56], uint64(g.Permission))

	return data, nil
}
