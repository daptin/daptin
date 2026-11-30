package actions

import (
	"fmt"
	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/actionresponse"
	"github.com/daptin/daptin/server/resource"
	"github.com/jmoiron/sqlx"
	log "github.com/sirupsen/logrus"
	"io"
	"net/mail"

	//"context"
	"bytes"
	"golang.org/x/oauth2"
	"net/http"
	"strings"
	"time"
)

type ouathProfileExchangePerformer struct {
	responseAttrs map[string]interface{}
	cruds         map[string]*resource.DbResource
}

func (d *ouathProfileExchangePerformer) Name() string {
	return "oauth.profile.exchange"
}

func GetTokensScope(tokUrl string, scope string, clientId string, clientSecret string, token string) (map[string]interface{}, error) {

	log.Printf("Profile url for token exchange: %v", tokUrl)
	urlParams := ""
	dat := map[string]interface{}{}

	//if len(clientSecret) > 0 {
	//	urlParams = urlParams + "&key=" + clientSecret
	//}

	//if len(token) > 0 {
	//	urlParams = urlParams
	//}

	scope = strings.TrimSpace(scope)
	if len(scope) > 0 {
		//urlParams = urlParams + "&scope=" + scope
	}

	body := bytes.NewBuffer([]byte(urlParams))

	tokUrl = tokUrl + urlParams

	req, err := http.NewRequest("GET", tokUrl, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	if len(token) > 0 {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	tenSeconds, err := time.ParseDuration("10s")
	client := &http.Client{
		Timeout: tenSeconds,
	}
	resp, err := client.Do(req)
	if err != nil {
		return dat, err
	}

	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("OAuth profile request failed: HTTP %d", resp.StatusCode)
	}
	rsBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	err = json.Unmarshal(rsBody, &dat)
	if err != nil {
		return dat, err
	}

	return dat, err
}

type TokenResponse struct {
	oauth2.Token
	Scope string
}

func (d *ouathProfileExchangePerformer) DoAction(request actionresponse.Outcome, inFieldMap map[string]interface{}, transaction *sqlx.Tx) (api2go.Responder, []actionresponse.ActionResponse, []error) {

	authenticator := inFieldMap["authenticator"].(string)
	token := inFieldMap["token"].(string)

	conf, _, connection, err := GetOauthConnectionDescription(authenticator, d.cruds["oauth_connect"], transaction)

	if err != nil {
		return nil, nil, []error{err}
	}

	var oauthToken *oauth2.Token
	token_type := inFieldMap["token_type"]
	if token_type != nil {
		oauthToken, err = d.cruds["oauth_token"].GetTokenByTokenName(token_type.(string), transaction)
		resource.CheckErr(err, "No existing token by name [%v]", token_type)
	}
	var tokenResponse map[string]interface{}
	if oauthToken == nil || !oauthToken.Valid() {
		if transaction != nil {
			err = transaction.Commit()
			if err != nil {
				return nil, nil, []error{err}
			}
		}
		tokenResponse, err = GetTokensScope(inFieldMap["profileUrl"].(string), strings.Join(conf.Scopes, ","), conf.ClientID, conf.ClientSecret, token)
		if transaction != nil {
			newTransaction, beginErr := d.cruds["world"].Connection().Beginx()
			if beginErr != nil {
				return nil, nil, []error{beginErr}
			}
			*transaction = *newTransaction
		}
		if err != nil {
			log.Errorf("Failed to exchange code for token during profile exchange: %v", err)
			return nil, nil, []error{err}
		}

		if token_type != nil {
			oauthToken, err = d.cruds["oauth_token"].GetTokenByTokenName(token_type.(string), transaction)

			oauthToken := oauth2.Token{}
			if tokenResponse["expires_in"] != nil {
				seconds := int(tokenResponse["expires_in"].(float64))
				oauthToken.Expiry = time.Now().Add(time.Duration(seconds) * time.Second)
				tokenResponse["expiry"] = oauthToken.Expiry.Unix()
			}

		}
	} else {
		tokenResponse = make(map[string]interface{})
		tokenResponse["access_token"] = oauthToken.AccessToken
		tokenResponse["refresh_token"] = oauthToken.RefreshToken
		tokenResponse["token_type"] = oauthToken.TokenType
		tokenResponse["expiry"] = oauthToken.Expiry.Unix()
	}

	// Login selects a local account by email. Only a provider-verified email
	// may reach the subsequent account lookup, creation, and JWT outcomes.
	if oauthBool(connection["allow_login"]) {
		if err := validateOAuthLoginProfile(tokenResponse); err != nil {
			return nil, nil, []error{err}
		}
	}

	responder := api2go.Response{
		Res: api2go.NewApi2GoModelWithData("oauth_profile", nil, 0, nil, tokenResponse),
	}

	return responder, []actionresponse.ActionResponse{
		{
			ResponseType: "ACTIONRESPONSE",
			Attributes: map[string]interface{}{
				"location": "/auth/signin",
				"window":   "self",
				"delay":    2000,
			},
		}}, nil
}

func validateOAuthLoginProfile(profile map[string]interface{}) error {
	emailValue := profile["email"]
	if emailValue == nil || emailValue == "" {
		emailValue = profile["emailAddress"]
	}
	email, ok := emailValue.(string)
	if !ok {
		return jwtTokenHTTPError(http.StatusUnauthorized, "OAuth login requires a verified email")
	}
	address, err := mail.ParseAddress(email)
	if err != nil || address.Address != email {
		return jwtTokenHTTPError(http.StatusUnauthorized, "OAuth login requires a verified email")
	}
	verified := false
	for _, claim := range []string{"email_verified", "verified_email"} {
		if value, present := profile[claim]; present {
			if value != true {
				return jwtTokenHTTPError(http.StatusUnauthorized, "OAuth login requires a verified email")
			}
			verified = true
		}
	}
	if !verified {
		return jwtTokenHTTPError(http.StatusUnauthorized, "OAuth login requires a verified email")
	}
	return nil
}

func NewOuathProfileExchangePerformer(initConfig *resource.CmsConfig, cruds map[string]*resource.DbResource) (actionresponse.ActionPerformerInterface, error) {

	handler := ouathProfileExchangePerformer{
		cruds: cruds,
	}

	return &handler, nil

}
