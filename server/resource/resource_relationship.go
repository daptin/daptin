package resource

import (
	"context"
	"database/sql"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/artpar/api2go/v2"
	"github.com/artpar/api2go/v2/jsonapi"
	"github.com/daptin/daptin/server/auth"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/doug-martin/goqu/v9"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

type relationshipMutationKey struct{}

// Scope linkage permissions to the resource being mutated.
func (dbResource *DbResource) relationshipMutationRequest(req *http.Request) *http.Request {
	return req.WithContext(context.WithValue(req.Context(), relationshipMutationKey{}, dbResource))
}

func (dbResource *DbResource) isRelationshipMutation(req *http.Request) bool {
	target, _ := req.Context().Value(relationshipMutationKey{}).(*DbResource)
	return target == dbResource
}

// FindRelationship reads linkage through the parent resource's relation
// metadata. Both the parent check and related row lookup use the normal
// resource lifecycle in one transaction.
func (dbResource *DbResource) FindRelationship(id string, relation jsonapi.Reference, req api2go.Request) (uint, api2go.Responder, error) {
	if req.PlainRequest == nil {
		return 0, nil, fmt.Errorf("missing relationship request")
	}
	if id == "mine" && dbResource.tableInfo.TableName == "user_account" {
		user, _ := req.PlainRequest.Context().Value("user").(*auth.SessionUser)
		if user == nil {
			return 0, nil, api2go.NewHTTPError(nil, "Forbidden", http.StatusForbidden)
		}
		id = user.UserReferenceId.String()
	}
	parsedID, err := uuid.Parse(id)
	if err != nil {
		return 0, nil, api2go.NewHTTPError(err, "invalid relationship id", http.StatusBadRequest)
	}
	offset, hasOffset := req.QueryParams["page[offset]"]
	limit, hasLimit := req.QueryParams["page[limit]"]
	if hasOffset || hasLimit {
		if !hasOffset || !hasLimit || len(offset) == 0 || len(limit) == 0 || len(req.QueryParams["page[number]"]) > 0 || len(req.QueryParams["page[size]"]) > 0 {
			return 0, nil, api2go.NewHTTPError(nil, "use one relationship pagination style", http.StatusBadRequest)
		}
		if _, err := strconv.ParseUint(offset[0], 10, 32); err != nil {
			return 0, nil, api2go.NewHTTPError(err, "invalid relationship offset", http.StatusBadRequest)
		}
		value, err := strconv.ParseUint(limit[0], 10, 32)
		if err != nil || value == 0 {
			return 0, nil, api2go.NewHTTPError(err, "invalid relationship limit", http.StatusBadRequest)
		}
	} else {
		for _, key := range []string{"page[number]", "page[size]"} {
			if values := req.QueryParams[key]; len(values) > 0 {
				value, err := strconv.ParseUint(values[0], 10, 32)
				if err != nil || value == 0 {
					return 0, nil, api2go.NewHTTPError(err, "invalid relationship page", http.StatusBadRequest)
				}
			}
		}
	}

	_, forward, ok := dbResource.relationshipDefinition(relation)
	target := dbResource.Cruds[relation.Type]
	if !ok || target == nil {
		return 0, nil, api2go.NewHTTPError(nil, "related resource unavailable", http.StatusNotFound)
	}

	tx, err := dbResource.BeginTransaction(req.PlainRequest.Context())
	if err != nil {
		return 0, nil, err
	}
	defer tx.Rollback()
	parentRequest := req
	parentRequest.QueryParams = nil
	parentRequest.Pagination = nil
	parent, err := dbResource.FindOneWithTransaction(daptinid.DaptinReferenceId(parsedID), parentRequest, tx)
	if err != nil {
		return 0, nil, err
	}

	targetRequest := parentRequest
	targetRequest.PlainRequest = req.PlainRequest.WithContext(WithMeteringInternal(req.PlainRequest.Context()))

	// The FK on the authorized parent identifies the one target to authorize.
	if forward && relation.Relationship == jsonapi.ToOneRelationship {
		ref := daptinid.InterfaceToDIR(parent.Result().(api2go.Api2GoModel).GetAttributes()[relation.Name])
		data := &jsonapi.RelationshipDataContainer{}
		if ref != daptinid.NullReferenceId {
			response, err := target.FindOneWithTransaction(ref, targetRequest, tx)
			if err == nil {
				data.DataObject = &jsonapi.RelationshipData{Type: relation.Type, ID: response.Result().(api2go.Api2GoModel).GetID()}
			} else if e, ok := err.(api2go.HTTPError); !ok || (e.Status() != http.StatusForbidden && e.Status() != http.StatusNotFound) {
				return 0, nil, err
			}
		}
		return 0, NewResponse(nil, jsonapi.Relationship{Data: data}, http.StatusOK, nil), tx.Commit()
	}
	query := make(map[string][]string, len(req.QueryParams)+2)
	for key, values := range req.QueryParams {
		query[key] = append([]string(nil), values...)
	}
	delete(query, "included_relations")
	query[dbResource.tableInfo.TableName+"_id"] = []string{id}
	query[dbResource.tableInfo.TableName+"Name"] = []string{relation.Name}
	targetRequest.QueryParams = query
	targetRequest.Pagination = req.Pagination
	count, found, err := target.PaginatedFindAllWithTransaction(targetRequest, tx)
	if err != nil {
		return 0, nil, err
	}
	if found == nil {
		return 0, nil, fmt.Errorf("related resource returned no response")
	}
	linked := make([]jsonapi.RelationshipData, 0)
	switch rows := found.Result().(type) {
	case []api2go.Api2GoModel:
		linked = make([]jsonapi.RelationshipData, 0, len(rows))
		for _, row := range rows {
			identifier, err := relationshipTargetID(row)
			if err != nil {
				return 0, nil, err
			}
			linked = append(linked, jsonapi.RelationshipData{Type: relation.Type, ID: identifier})
		}
	case api2go.Api2GoModel:
		identifier, err := relationshipTargetID(rows)
		if err != nil {
			return 0, nil, err
		}
		linked = append(linked, jsonapi.RelationshipData{Type: relation.Type, ID: identifier})
	case nil:
	default:
		return 0, nil, fmt.Errorf("unexpected relationship result %T", rows)
	}
	data := &jsonapi.RelationshipDataContainer{DataArray: linked}
	if relation.Relationship == jsonapi.ToOneRelationship {
		data.DataArray = nil
		if len(linked) > 0 {
			data.DataObject = &linked[0]
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, nil, err
	}
	return count, NewResponse(parent.Metadata(), jsonapi.Relationship{
		Data: data,
	}, http.StatusOK, nil), nil
}

func relationshipTargetID(row api2go.Api2GoModel) (string, error) {
	if related := row.GetColumnOriginalValue("relation_reference_id"); related != nil {
		reference := daptinid.InterfaceToDIR(related)
		if reference == daptinid.NullReferenceId {
			return "", fmt.Errorf("invalid related resource reference id")
		}
		return reference.String(), nil
	}
	return row.GetID(), nil
}

func (dbResource *DbResource) RelationshipReferences() []jsonapi.Reference {
	return dbResource.model.GetReferences()
}

func (dbResource *DbResource) relationshipDefinition(reference jsonapi.Reference) (api2go.TableRelation, bool, bool) {
	for _, relation := range dbResource.model.GetRelations() {
		if relation.GetSubject() == dbResource.model.GetName() && relation.GetObjectName() == reference.Name && relation.GetObject() == reference.Type {
			return relation, true, true
		}
		if relation.GetObject() == dbResource.model.GetName() && relation.GetSubjectName() == reference.Name && relation.GetSubject() == reference.Type {
			return relation, false, true
		}
	}
	return api2go.TableRelation{}, false, false
}

// MutateRelationship decodes JSON:API linkage and applies it through the normal
// update lifecycle. The owning transaction includes replacements and removals.
func (dbResource *DbResource) MutateRelationship(id string, reference jsonapi.Reference, body stdjson.RawMessage, req api2go.Request) error {
	relation, forward, ok := dbResource.relationshipDefinition(reference)
	if !ok {
		return api2go.NewHTTPError(nil, "relationship not found", http.StatusNotFound)
	}
	many := reference.Relationship == jsonapi.ToManyRelationship
	joinBacked := relation.GetRelation() == "has_many" || relation.GetRelation() == "has_many_and_belongs_to_many"
	method := req.PlainRequest.Method
	if !many && method != http.MethodPatch {
		return api2go.NewHTTPError(nil, "use PATCH on a to-one relationship", http.StatusMethodNotAllowed)
	}
	invalidData := api2go.NewHTTPError(nil, "invalid relationship data", http.StatusBadRequest)
	type relationshipEntry struct {
		jsonapi.RelationshipData
		Attributes map[string]stdjson.RawMessage `json:"attributes"`
	}
	var entries []relationshipEntry
	if many {
		if err := stdjson.Unmarshal(body, &entries); err != nil || entries == nil {
			return invalidData
		}
	} else {
		var entry *relationshipEntry
		if err := stdjson.Unmarshal(body, &entry); err != nil {
			return invalidData
		}
		if entry != nil {
			entries = append(entries, *entry)
		}
	}
	ids := make([]string, 0, len(entries))
	values := make([]map[string]interface{}, 0, len(entries))
	seen := make(map[string]bool, len(entries))
	var grant, expectedGrant stdjson.RawMessage
	for _, entry := range entries {
		if entry.Type != reference.Type {
			return api2go.NewHTTPError(nil, "resource type does not match relationship", http.StatusConflict)
		}
		ref, err := uuid.Parse(entry.ID)
		if err != nil || ref == uuid.Nil {
			return invalidData
		}
		normalized := ref.String()
		if len(entry.Attributes) > 0 && (seen[normalized] || !joinBacked || method == http.MethodDelete) {
			return invalidData
		}
		if !seen[normalized] {
			value := map[string]interface{}{"id": normalized, "reference_id": normalized, reference.Name: normalized}
			attributes := make(map[string]interface{}, len(entry.Attributes))
			for name, raw := range entry.Attributes {
				switch name {
				case "permission":
					grant = raw
				case "expected_permission":
					expectedGrant = raw
				default:
					var item interface{}
					if err := stdjson.Unmarshal(raw, &item); err != nil {
						return api2go.NewHTTPError(nil, "invalid link field: "+name, http.StatusUnprocessableEntity)
					}
					attributes[name] = item
				}
			}
			if len(attributes) > 0 {
				value["attributes"] = attributes
			}
			ids = append(ids, normalized)
			values = append(values, value)
			seen[normalized] = true
		}
	}

	if id == "mine" && dbResource.model.GetName() == USER_ACCOUNT_TABLE_NAME {
		if user, _ := req.PlainRequest.Context().Value("user").(*auth.SessionUser); user != nil {
			id = user.UserReferenceId.String()
		}
	}
	parentID, err := uuid.Parse(id)
	if err != nil || parentID == uuid.Nil {
		return api2go.NewHTTPError(nil, "invalid parent reference ID", http.StatusBadRequest)
	}
	tx, err := dbResource.BeginResourceMutation(&req)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if grant != nil || expectedGrant != nil {
		if len(entries) != 1 || values[0]["attributes"] != nil || (method != http.MethodPatch && method != http.MethodPost) ||
			relation.GetRelation() != "has_many" || relation.GetObject() != "usergroup" ||
			relation.GetObjectName() != "usergroup_id" || relation.GetSubjectName() != relation.GetSubject()+"_id" ||
			relation.GetSubject() == USER_ACCOUNT_TABLE_NAME {
			return api2go.NewHTTPError(nil, "permission requires a single resource sharing link", http.StatusBadRequest)
		}
		var mask *int64
		const groupRights = auth.GroupCRUD | auth.GroupExecute
		if err := stdjson.Unmarshal(grant, &mask); err != nil || mask == nil || auth.AuthPermission(*mask)&^groupRights != 0 {
			return api2go.NewHTTPError(nil, "permission must be an integer containing only group rights", http.StatusUnprocessableEntity)
		}
		var expected *int64
		if expectedGrant != nil {
			if err := stdjson.Unmarshal(expectedGrant, &expected); err != nil || expected == nil || *expected < 0 {
				return api2go.NewHTTPError(nil, "invalid expected permission", http.StatusUnprocessableEntity)
			}
		}
		subject, object := daptinid.DaptinReferenceId(parentID), daptinid.InterfaceToDIR(ids[0])
		if !forward {
			subject, object = object, subject
		}
		if err := dbResource.setRelationshipGrant(relation, subject, object, *mask, expected, req, tx); err != nil {
			return err
		}
		return tx.Commit()
	}

	parent, err := dbResource.GetReferenceIdToObjectWithTransaction(dbResource.model.GetName(), daptinid.DaptinReferenceId(parentID), tx)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && parent == nil) {
		return api2go.NewHTTPError(nil, "parent resource not found", http.StatusNotFound)
	}
	if err != nil {
		return err
	}
	model := api2go.NewApi2GoModelWithData(dbResource.model.GetName(), nil, 0, nil, parent)
	if method == http.MethodDelete {
		model.DeleteIncludes = map[string][]string{reference.Name: ids}
	} else if forward && !many {
		var target interface{}
		if len(ids) > 0 {
			target = ids[0]
		} else if column, exists := dbResource.tableInfo.GetColumnByName(relation.GetObjectName()); exists && !column.IsNullable {
			return api2go.NewHTTPError(nil, "relationship is required", http.StatusUnprocessableEntity)
		}
		model.SetAttributes(map[string]interface{}{"reference_id": parentID, reference.Name: target})
	} else if !many || method != http.MethodPatch || len(values) > 0 {
		model.SetAttributes(map[string]interface{}{"reference_id": parentID, reference.Name: values})
	}
	linkageName := ""
	if many && method != http.MethodDelete {
		linkageName = reference.Name
	}
	middlewareRequest := req
	middlewareRequest.PlainRequest = dbResource.relationshipMutationRequest(req.PlainRequest)
	if _, err := dbResource.updateWithTransaction(model, middlewareRequest, tx, dbResource.ms.BeforeUpdate, dbResource.ms.AfterUpdate,
		func(obj interface{}, _ api2go.Request, tx *sqlx.Tx) (map[string]interface{}, error) {
			return dbResource.updateResource(obj, req, tx, linkageName)
		}); err != nil {
		return err
	}
	return tx.Commit()
}

// applyLinkAttributes validates fields on the dedicated linkage routes and
// retains the existing attribute handling for regular record updates.
func applyLinkAttributes(relation api2go.TableRelation, item map[string]interface{}, linkage, forward bool) (bool, error) {
	attributes, _ := item["attributes"].(map[string]interface{})
	delete(item, "attributes")
	hasColumns := false
	for name, value := range attributes {
		if linkage && !writableRelationshipColumn(relation, name) {
			return false, api2go.NewHTTPError(nil, "unknown or read-only link field: "+name, http.StatusUnprocessableEntity)
		}
		if value == nil {
			if linkage {
				return false, api2go.NewHTTPError(nil, "invalid link field: "+name, http.StatusUnprocessableEntity)
			}
			continue
		}
		if name == "reference_id" || (!linkage && forward && !declaredRelationshipColumn(relation, name, true)) {
			continue
		}
		item[name] = value
		hasColumns = true
	}
	return hasColumns, nil
}

func writableRelationshipColumn(relation api2go.TableRelation, name string) bool {
	switch name {
	case "", "id", "reference_id", "permission", "expected_permission", "version", "created_at", "updated_at", "__type",
		USER_ACCOUNT_ID_COLUMN, auth.AuthVersionColumn, relation.GetSubjectName(), relation.GetObjectName():
		return false
	}
	return declaredRelationshipColumn(relation, name, false)
}

func declaredRelationshipColumn(relation api2go.TableRelation, name string, allowDisplayName bool) bool {
	for _, col := range relation.Columns {
		if name == col.ColumnName || ((allowDisplayName || col.ColumnName == "") && name == col.Name) {
			return true
		}
	}
	return false
}

// setRelationshipGrant authorizes sharing on the resource side of the link,
// regardless of which endpoint names the relationship.
func (dbResource *DbResource) setRelationshipGrant(relation api2go.TableRelation, subject, group daptinid.DaptinReferenceId,
	mask int64, expected *int64, req api2go.Request, tx *sqlx.Tx) error {
	user, _ := req.PlainRequest.Context().Value("user").(*auth.SessionUser)
	if user == nil || user.UserReferenceId == daptinid.NullReferenceId {
		return api2go.NewHTTPError(nil, "sharing denied", http.StatusForbidden)
	}
	resource := dbResource.Cruds[relation.GetSubject()]
	groups := dbResource.Cruds["usergroup"]
	join := dbResource.Cruds[relation.GetJoinTableName()]
	if err := resource.lockRowByWhereWithTransaction(tx, goqu.Ex{"reference_id": subject[:]}); err != nil {
		return err
	}
	subjectID, err := GetReferenceIdToIdWithTransaction(relation.GetSubject(), subject, tx)
	if err != nil {
		return relationshipTargetLookupError(err)
	}
	groupID, err := GetReferenceIdToIdWithTransaction("usergroup", group, tx)
	if err != nil {
		return relationshipTargetLookupError(err)
	}
	if !IsAdminWithTransaction(user, tx) {
		row := resource.GetObjectPermissionByIdWithTransaction(relation.GetSubject(), subjectID, tx)
		table := resource.GetTablePermission(relation.GetSubject(), tx)
		groupTable := groups.GetTablePermission("usergroup", tx)
		groupRow := getUsergroupPermission(group, tx)
		admin := dbResource.AdministratorGroupId
		if row.UserId != user.UserReferenceId || !row.CanUpdate(user.UserReferenceId, nil, admin) ||
			!table.CanUpdate(user.UserReferenceId, user.Groups, admin) ||
			!groupTable.CanRefer(user.UserReferenceId, user.Groups, admin) || !groupRow.CanRefer(user.UserReferenceId, user.Groups, admin) {
			return api2go.NewHTTPError(nil, "sharing denied", http.StatusForbidden)
		}
	}
	links, err := relationshipLinks(relation, subjectID, groupID, tx)
	if err != nil {
		return err
	}
	if len(links) > 1 {
		return api2go.NewHTTPError(nil, "ambiguous sharing link", http.StatusConflict)
	}
	if expected != nil && (len(links) == 0 || links[0]["permission"] != *expected) {
		return api2go.NewHTTPError(nil, "sharing permission changed", http.StatusConflict)
	}
	if len(links) == 0 {
		if req.PlainRequest.Method != http.MethodPost {
			return api2go.NewHTTPError(nil, "sharing link not found", http.StatusNotFound)
		}
		attributes := map[string]interface{}{relation.GetSubjectName(): subject.String(), relation.GetObjectName(): group.String()}
		create := func(obj interface{}, req api2go.Request, tx *sqlx.Tx) (api2go.Responder, error) {
			return join.createWithTransaction(obj, req, tx,
				lifecycleInterceptors(join.ms.BeforeCreate), lifecycleInterceptors(join.ms.AfterCreate),
				func(obj interface{}, req api2go.Request, tx *sqlx.Tx) (map[string]interface{}, error) {
					return join.createWithoutFilter(obj, req, tx, mask, func(string, daptinid.DaptinReferenceId) bool { return true })
				})
		}
		return join.writeRelationshipLink(nil, attributes, req, tx, create, join.updateAfterAuthorizationWithTransaction)
	}
	return join.writeRelationshipLink(links[0], map[string]interface{}{"permission": mask}, req, tx,
		nil, join.updateAfterAuthorizationWithTransaction)
}

// relationshipLinks finds association rows by the schema's two endpoints.
func relationshipLinks(relation api2go.TableRelation, subjectID, objectID interface{}, tx *sqlx.Tx) ([]map[string]interface{}, error) {
	return GetObjectByWhereClauseWithTransaction(relation.GetJoinTableName(), tx, goqu.Ex{
		relation.GetSubjectName(): subjectID,
		relation.GetObjectName():  objectID,
	})
}

// saveRelationshipLink applies an association through the generated resource.
// The caller supplies the create entry point for its already-established authorization boundary.
func (dbResource *DbResource) saveRelationshipLink(relation api2go.TableRelation, subjectID, objectID interface{},
	attributes map[string]interface{}, hasColumns bool, req api2go.Request, tx *sqlx.Tx,
	create func(interface{}, api2go.Request, *sqlx.Tx) (api2go.Responder, error)) error {
	links, err := relationshipLinks(relation, subjectID, objectID, tx)
	if err != nil {
		return err
	}
	request := (&http.Request{URL: req.PlainRequest.URL}).WithContext(req.PlainRequest.Context())
	req = api2go.Request{PlainRequest: request}
	if len(links) == 0 {
		return dbResource.writeRelationshipLink(nil, attributes, req, tx, create, dbResource.UpdateWithTransaction)
	}
	if !hasColumns {
		return nil
	}
	attributes[relation.GetSubjectName()] = subjectID
	attributes[relation.GetObjectName()] = objectID
	return dbResource.writeRelationshipLink(links[0], attributes, req, tx, create, dbResource.UpdateWithTransaction)
}

// writeRelationshipLink applies a prepared link through the resource lifecycle.
// Each caller supplies the entry points for its authorization boundary.
func (dbResource *DbResource) writeRelationshipLink(existing, attributes map[string]interface{}, req api2go.Request, tx *sqlx.Tx,
	create, update func(interface{}, api2go.Request, *sqlx.Tx) (api2go.Responder, error)) error {
	request := req.PlainRequest.WithContext(req.PlainRequest.Context())
	req.PlainRequest = request
	if existing == nil {
		request.Method = http.MethodPost
		model := api2go.NewApi2GoModel(dbResource.model.GetName(), nil, int64(auth.DEFAULT_PERMISSION), nil)
		model.SetAttributes(attributes)
		_, err := create(model, req, tx)
		return err
	}

	existing["reference_id"] = daptinid.InterfaceToDIR(existing["reference_id"])
	model := api2go.NewApi2GoModelWithData(dbResource.model.GetName(), nil, int64(auth.DEFAULT_PERMISSION), nil, existing)
	model.SetAttributes(attributes)
	if !model.IsDirty() {
		return nil
	}
	request.Method = http.MethodPatch
	_, err := update(model, req, tx)
	return err
}

func (dbResource *DbResource) deleteRelationshipLinks(links []map[string]interface{}, req api2go.Request, tx *sqlx.Tx) error {
	request := (&http.Request{Method: http.MethodDelete, URL: req.PlainRequest.URL}).WithContext(req.PlainRequest.Context())
	req = api2go.Request{PlainRequest: request}
	for _, link := range links {
		if _, err := dbResource.deleteAfterAuthorizationWithTransaction(daptinid.InterfaceToDIR(link["reference_id"]), req, tx); err != nil {
			return err
		}
	}
	return nil
}
