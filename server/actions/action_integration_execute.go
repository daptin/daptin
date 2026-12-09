package actions

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/actionresponse"
	"github.com/daptin/daptin/server/auth"
	"github.com/daptin/daptin/server/dbresourceinterface"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/resource"
	"github.com/getkin/kin-openapi/openapi2"
	"github.com/getkin/kin-openapi/openapi2conv"
	"github.com/getkin/kin-openapi/openapi3"
	"github.com/ghodss/yaml"
	gorillawebsocket "github.com/gorilla/websocket"
	"github.com/jmoiron/sqlx"
	log "github.com/sirupsen/logrus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	reflectionv1alpha "google.golang.org/grpc/reflection/grpc_reflection_v1alpha"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
)

// Mode defines a mode of operation for example generation.
type Mode int

const (
	// ModeRequest is for the request body (writes to the server)
	ModeRequest Mode = iota
	// ModeResponse is for the response body (reads from the server)
	ModeResponse
)

/*
*

	Integration action performer
*/
type integrationActionPerformer struct {
	cruds            map[string]*resource.DbResource
	integration      resource.Integration
	router           *openapi3.T
	commandMap       map[string]*openapi3.Operation
	pathMap          map[string]string
	methodMap        map[string]string
	encryptionSecret []byte
	runtimeState     func(*sqlx.Tx) (string, bool, error)
}

const (
	integrationTransportREST      = "rest"
	integrationTransportGraphQL   = "graphql"
	integrationTransportGRPC      = "grpc"
	integrationTransportWebSocket = "websocket"
)

type integrationTransportConfig struct {
	Transport                 string
	UpstreamPath              string
	Timeout                   time.Duration
	GraphQLDocument           string
	GraphQLOperationName      string
	GRPCService               string
	GRPCMethod                string
	GRPCDescriptorBase64      string
	WebSocketMessageTemplate  string
	WebSocketResponseSelector string
}

type integrationTransportAuth struct {
	ProtectedHeaders     map[string]bool
	ProtectedQueryParams map[string]bool
	Headers              map[string]string
	QueryParams          map[string]interface{}
}

// Name of the action
func (d *integrationActionPerformer) Name() string {
	return d.integration.Name
}

// Perform integration api
func (d *integrationActionPerformer) DoAction(request actionresponse.Outcome, inFieldMap map[string]interface{}, transaction *sqlx.Tx) (api2go.Responder, []actionresponse.ActionResponse, []error) {
	if d.runtimeState == nil {
		return nil, nil, []error{errors.New("integration runtime state is not available")}
	}
	currentName, enabled, err := d.runtimeState(transaction)
	if err != nil {
		return nil, nil, []error{fmt.Errorf("integration [%s] is not available: %w", d.integration.Name, err)}
	}
	if !enabled || currentName != d.integration.Name {
		return nil, nil, []error{fmt.Errorf("integration [%s] is not enabled", d.integration.Name)}
	}

	operation, ok := d.commandMap[request.Method]
	method := strings.ToUpper(d.methodMap[request.Method])
	path, ok := d.pathMap[request.Method]
	pathItem := d.router.Paths.Find(path)

	if !ok || operation == nil || pathItem == nil {
		return nil, nil, []error{errors.New("no such method")}
	}

	transportConfig, err := integrationTransportConfigFromOperation(operation, request.Method)
	if err != nil {
		return nil, nil, []error{err}
	}

	if transportConfig.Transport == integrationTransportREST {
		switch method {
		case http.MethodPost, http.MethodGet, http.MethodDelete, http.MethodPatch, http.MethodPut, http.MethodOptions:
		default:
			return nil, nil, []error{fmt.Errorf("unsupported integration HTTP method %q", method)}
		}
	}

	basePath, err := selectedIntegrationServerBaseURL(d.router, pathItem, operation)
	if err != nil {
		return nil, nil, []error{err}
	}
	requestPath := path
	if transportConfig.UpstreamPath != "" {
		requestPath = transportConfig.UpstreamPath
	}
	var requestURL *url.URL
	if transportConfig.Transport != integrationTransportGRPC {
		requestURL, err = integrationOperationURL(basePath, requestPath, inFieldMap)
		if err != nil {
			return nil, nil, []error{err}
		}
		if transportConfig.Transport != integrationTransportWebSocket && requestURL.Scheme != "http" && requestURL.Scheme != "https" {
			return nil, nil, []error{errors.New("HTTP integration requires an HTTP(S) server URL")}
		}
	}

	headers := make(http.Header)
	query := make(url.Values)
	var body []byte
	var contentType string
	var formValues map[string]interface{}

	if transportConfig.Transport == integrationTransportREST && operation.RequestBody != nil {

		requestBodyRef := operation.RequestBody.Value
		requestContent := requestBodyRef.Content

		for mediaType, spec := range requestContent {
			if spec == nil {
				continue
			}
			switch mediaType {
			case "application/json":

				requestBody, err := CreateIntegrationRequestBodyFromSchemaRef(ModeRequest, mediaType, spec.Schema, inFieldMap)
				if err != nil {
					return nil, nil, []error{api2go.NewHTTPError(nil, "invalid integration request body", http.StatusBadRequest)}
				} else if requestBody != nil {
					contentType = "application/json; charset=UTF-8"
					switch value := requestBody.(type) {
					case string:
						body = []byte(value)
					case []byte:
						body = value
					case *bytes.Buffer:
						body = value.Bytes()
					default:
						body, err = stdjson.Marshal(value)
						if err != nil {
							return nil, nil, []error{api2go.NewHTTPError(nil, "invalid integration request body", http.StatusBadRequest)}
						}
					}
				}

			case "application/x-www-form-urlencoded":
				requestBody, err := CreateIntegrationRequestBodyFromSchemaRef(ModeRequest, mediaType, spec.Schema, inFieldMap)
				if err != nil {
					return nil, nil, []error{api2go.NewHTTPError(nil, "invalid integration request body", http.StatusBadRequest)}
				} else if requestBody != nil {
					formValues, _ = requestBody.(map[string]interface{})
					if formValues == nil {
						return nil, nil, []error{api2go.NewHTTPError(nil, "invalid integration form body", http.StatusBadRequest)}
					}
				}
			case "multipart/form-data":
				if requestContent.Get("application/json") != nil || requestContent.Get("application/x-www-form-urlencoded") != nil {
					continue
				}
				body, contentType, err = createIntegrationMultipartBody(spec, inFieldMap)
				if err != nil {
					return nil, nil, []error{api2go.NewHTTPError(nil, "invalid integration request body", http.StatusBadRequest)}
				}

			}
		}
	}

	transportAuth, err := d.resolveIntegrationTransportAuth(operation, inFieldMap, transaction)
	if err != nil {
		return nil, nil, []error{err}
	}
	protectedHeaders := transportAuth.ProtectedHeaders
	protectedQueryParams := transportAuth.ProtectedQueryParams

	if method == http.MethodGet {
		for key, value := range formValues {
			query.Add(key, fmt.Sprint(value))
		}
	}

	parameters := operation.Parameters
	for _, param := range parameters {

		if param.Value.In == "path" {
			continue
		}

		if param.Value.In == "body" {
			continue
		}
		if transportConfig.Transport == integrationTransportREST && param.Value.In == "header" {
			if isIntegrationRuntimeParameter(d.router, param.Value, protectedHeaders, protectedQueryParams) {
				continue
			}
			value, err := CreateRequestBody(ModeRequest, "application/json", param.Value.Name, param.Value.Schema.Value, inFieldMap)
			if err != nil {
				return nil, nil, []error{api2go.NewHTTPError(nil, "invalid integration request parameter", http.StatusBadRequest)}
			}
			if value == nil {
				continue
			}
			headers.Add(param.Value.Name, value.(string))

		}

		if transportConfig.Transport == integrationTransportREST && param.Value.In == "query" {
			if isIntegrationRuntimeParameter(d.router, param.Value, protectedHeaders, protectedQueryParams) {
				continue
			}
			value, err := CreateRequestBody(ModeRequest, "application/x-www-form-urlencoded", param.Value.Name, param.Value.Schema.Value, inFieldMap)
			if err != nil {
				return nil, nil, []error{api2go.NewHTTPError(nil, "invalid integration request parameter", http.StatusBadRequest)}
			}
			if value == nil {
				continue
			}
			query.Add(param.Value.Name, fmt.Sprint(value))
		}

	}

	for key, value := range transportAuth.Headers {
		headers.Set(key, value)
	}
	for key, value := range transportAuth.QueryParams {
		query.Add(key, fmt.Sprint(value))
	}
	if requestURL != nil && headers.Get("Host") != "" && !strings.EqualFold(headers.Get("Host"), requestURL.Host) {
		return nil, nil, []error{api2go.NewHTTPError(nil, "integration Host header must match the configured server", http.StatusBadRequest)}
	}
	if len(formValues) > 0 && method != http.MethodGet {
		if body != nil {
			for key, value := range formValues {
				query.Add(key, fmt.Sprint(value))
			}
		} else {
			form := make(url.Values, len(formValues))
			for key, value := range formValues {
				form.Set(key, fmt.Sprint(value))
			}
			contentType = "application/x-www-form-urlencoded; charset=UTF-8"
			body = []byte(form.Encode())
		}
	}

	if transportConfig.Transport == integrationTransportGraphQL {
		graphqlBody, err := createGraphQLIntegrationRequestBody(d.router, operation, transportConfig, inFieldMap, protectedHeaders, protectedQueryParams)
		if err != nil {
			return nil, nil, []error{err}
		}
		method = http.MethodPost
		contentType = "application/json; charset=UTF-8"
		body, err = stdjson.Marshal(graphqlBody)
		if err != nil {
			return nil, nil, []error{api2go.NewHTTPError(nil, "invalid integration request body", http.StatusBadRequest)}
		}
	}

	if transportConfig.Transport != integrationTransportGraphQL &&
		transportConfig.Transport != integrationTransportWebSocket &&
		transportConfig.Transport != integrationTransportGRPC &&
		transportConfig.Transport != integrationTransportREST {
		return nil, nil, []error{fmt.Errorf("integration transport [%s] is not supported", transportConfig.Transport)}
	}

	parent := context.Background()
	httpRequest, _ := inFieldMap["httpRequest"].(*http.Request)
	if httpRequest != nil {
		parent = httpRequest.Context()
	}
	workContext, cancel := context.WithTimeout(parent, transportConfig.Timeout)
	defer cancel()
	if err := workContext.Err(); err != nil {
		return nil, nil, []error{integrationHTTPUpstreamError(err, "integration upstream unavailable")}
	}
	deadline, _ := workContext.Deadline()
	if err := resource.EnsureActionReservationDeadline(httpRequest, deadline, transaction); err != nil {
		return nil, nil, []error{err}
	}

	if transaction != nil {
		err = transaction.Commit()
		if err != nil {
			return nil, nil, []error{err}
		}
	}
	if err := workContext.Err(); err != nil {
		return nil, nil, []error{integrationHTTPUpstreamError(err, "integration upstream unavailable")}
	}

	switch transportConfig.Transport {
	case integrationTransportWebSocket:
		res, statusCode, err := executeWebSocketIntegrationTransport(workContext, requestURL.String(), operation, transportConfig, inFieldMap, transportAuth)
		if transaction != nil && d.cruds["world"] != nil {
			newTransaction, beginErr := d.cruds["world"].Connection().Beginx()
			if beginErr != nil {
				return nil, nil, []error{beginErr}
			}
			*transaction = *newTransaction
		}
		if err != nil {
			return nil, nil, []error{err}
		}
		responseType := d.integration.Name + "." + request.Method + ".response"
		responder := resource.NewResponse(nil, integrationResponseModel(responseType, res), statusCode, nil)
		return responder, []actionresponse.ActionResponse{
			resource.NewActionResponse(responseType, res),
			resource.NewActionResponse(d.integration.Name+"."+request.Method+".statusCode", statusCode),
		}, nil
	case integrationTransportGRPC:
		res, statusCode, err := executeGRPCIntegrationTransport(workContext, basePath, operation, transportConfig, inFieldMap, transportAuth)
		if transaction != nil && d.cruds["world"] != nil {
			newTransaction, beginErr := d.cruds["world"].Connection().Beginx()
			if beginErr != nil {
				return nil, nil, []error{beginErr}
			}
			*transaction = *newTransaction
		}
		if err != nil {
			return nil, nil, []error{err}
		}
		responseType := d.integration.Name + "." + request.Method + ".response"
		responder := resource.NewResponse(nil, integrationResponseModel(responseType, res), statusCode, nil)
		return responder, []actionresponse.ActionResponse{
			resource.NewActionResponse(responseType, res),
			resource.NewActionResponse(d.integration.Name+"."+request.Method+".statusCode", statusCode),
		}, nil
	}

	upstreamRequest, err := http.NewRequestWithContext(workContext, method, requestURL.String(), bytes.NewReader(body))
	if err != nil {
		return nil, nil, []error{integrationHTTPUpstreamError(err, "integration upstream unavailable")}
	}
	if encodedQuery := query.Encode(); encodedQuery != "" {
		if upstreamRequest.URL.RawQuery != "" {
			upstreamRequest.URL.RawQuery += "&"
		}
		upstreamRequest.URL.RawQuery += encodedQuery
	}
	if contentType != "" && headers.Get("Content-Type") == "" {
		headers.Set("Content-Type", contentType)
	}
	upstreamRequest.Header = headers
	upstreamRequest.Header.Del("Host")

	client := *http.DefaultClient
	client.CheckRedirect = checkIntegrationRedirect
	resp, err := client.Do(upstreamRequest)
	if err != nil {
		return nil, nil, []error{integrationHTTPUpstreamError(err, "integration upstream unavailable")}
	}

	var res map[string]interface{}
	body, err = io.ReadAll(resp.Body)
	resp.Body.Close()
	if err == nil {
		err = stdjson.Unmarshal(body, &res)
	}
	if err != nil {
		return nil, nil, []error{integrationHTTPUpstreamError(err, "invalid integration upstream response")}
	}

	status := resp.StatusCode
	if status >= http.StatusBadRequest {
		failure := api2go.NewHTTPError(nil, "integration provider rejected request", status)
		failure.Errors = []api2go.Error{{Title: "integration provider rejected request", Meta: map[string]interface{}{
			"integration": d.integration.Name, "operation": request.Method, "response": res,
		}}}
		return nil, nil, []error{failure}
	}

	// Read and close the complete HTTP response before opening the next resource
	// transaction; a slow body must not hold a database transaction either.
	if transaction != nil && d.cruds["world"] != nil {
		newTransaction, beginErr := d.cruds["world"].Connection().Beginx()
		if beginErr != nil {
			return nil, nil, []error{beginErr}
		}
		*transaction = *newTransaction
	}

	responseType := d.integration.Name + "." + request.Method + ".response"
	responder := resource.NewResponse(nil, integrationResponseModel(responseType, res), status, nil)
	return responder, []actionresponse.ActionResponse{
		resource.NewActionResponse(responseType, res),
		resource.NewActionResponse(d.integration.Name+"."+request.Method+".statusCode", status),
	}, nil
}

func integrationResponseModel(responseType string, result map[string]interface{}) api2go.Api2GoModel {
	return api2go.NewApi2GoModelWithData(responseType, nil, 0, nil, cloneIntegrationResultMap(result))
}

// cloneIntegrationResultMap keeps Api2GoModel's normalization and internal
// __type attribute from mutating the raw upstream payload returned through the
// ActionResponse channel.
func cloneIntegrationResultMap(result map[string]interface{}) map[string]interface{} {
	if result == nil {
		return nil
	}
	cloned := make(map[string]interface{}, len(result))
	for key, value := range result {
		cloned[key] = cloneIntegrationResultValue(value)
	}
	return cloned
}

func cloneIntegrationResultValue(value interface{}) interface{} {
	switch typedValue := value.(type) {
	case map[string]interface{}:
		return cloneIntegrationResultMap(typedValue)
	case []interface{}:
		cloned := make([]interface{}, len(typedValue))
		for index, item := range typedValue {
			cloned[index] = cloneIntegrationResultValue(item)
		}
		return cloned
	default:
		return value
	}
}

func integrationTransportConfigFromOperation(operation *openapi3.Operation, operationID string) (integrationTransportConfig, error) {
	config := integrationTransportConfig{
		Transport: integrationTransportREST,
		Timeout:   10 * time.Second,
	}
	if operation == nil {
		return config, nil
	}
	transport, ok, err := openAPIExtensionString(operation.Extensions, "x-daptin-transport")
	if err != nil {
		return config, err
	}
	if ok && strings.TrimSpace(transport) != "" {
		config.Transport = strings.ToLower(strings.TrimSpace(transport))
	}

	upstreamPath, _, err := openAPIExtensionString(operation.Extensions, "x-daptin-upstream-path")
	if err != nil {
		return config, err
	}
	config.UpstreamPath = normalizeIntegrationUpstreamPath(upstreamPath)

	timeoutMillis, _, err := openAPIExtensionInt(operation.Extensions, "x-daptin-timeout-ms")
	if err != nil {
		return config, err
	}
	if timeoutMillis > 0 {
		if int64(timeoutMillis) > math.MaxInt64/int64(time.Millisecond) {
			return config, errors.New("x-daptin-timeout-ms exceeds the supported duration")
		}
		config.Timeout = time.Duration(timeoutMillis) * time.Millisecond
	}

	config.GraphQLDocument, _, err = openAPIExtensionString(operation.Extensions, "x-daptin-graphql-document")
	if err != nil {
		return config, err
	}
	config.GraphQLDocument = strings.TrimSpace(config.GraphQLDocument)
	config.GraphQLOperationName, _, err = openAPIExtensionString(operation.Extensions, "x-daptin-graphql-operation-name")
	if err != nil {
		return config, err
	}
	config.GraphQLOperationName = strings.TrimSpace(config.GraphQLOperationName)
	if config.Transport == integrationTransportREST && config.GraphQLDocument != "" {
		config.Transport = integrationTransportGraphQL
	}
	if config.Transport == integrationTransportGraphQL && config.UpstreamPath == "" {
		config.UpstreamPath = "/graphql"
	}

	config.GRPCService, _, err = openAPIExtensionString(operation.Extensions, "x-daptin-grpc-service")
	if err != nil {
		return config, err
	}
	config.GRPCService = strings.TrimSpace(config.GRPCService)
	config.GRPCMethod, _, err = openAPIExtensionString(operation.Extensions, "x-daptin-grpc-method")
	if err != nil {
		return config, err
	}
	config.GRPCMethod = strings.Trim(strings.TrimSpace(config.GRPCMethod), "/")
	if config.GRPCMethod == "" {
		config.GRPCMethod = operationID
	}
	config.GRPCDescriptorBase64, _, err = openAPIExtensionString(operation.Extensions, "x-daptin-grpc-descriptor-base64")
	if err != nil {
		return config, err
	}
	config.GRPCDescriptorBase64 = strings.TrimSpace(config.GRPCDescriptorBase64)

	config.WebSocketMessageTemplate, _, err = openAPIExtensionString(operation.Extensions, "x-daptin-websocket-message-template")
	if err != nil {
		return config, err
	}
	config.WebSocketResponseSelector, _, err = openAPIExtensionString(operation.Extensions, "x-daptin-websocket-response-selector")
	if err != nil {
		return config, err
	}
	config.WebSocketResponseSelector = strings.TrimSpace(config.WebSocketResponseSelector)

	switch config.Transport {
	case integrationTransportREST, integrationTransportGraphQL, integrationTransportGRPC, integrationTransportWebSocket:
	default:
		return config, fmt.Errorf("integration transport [%s] is not supported", config.Transport)
	}
	if config.Transport == integrationTransportGraphQL && config.GraphQLDocument == "" {
		return config, errors.New("x-daptin-graphql-document is required for graphql integration transport")
	}
	if config.Transport == integrationTransportGRPC && config.GRPCService == "" {
		return config, errors.New("x-daptin-grpc-service is required for grpc integration transport")
	}
	return config, nil
}

func normalizeIntegrationUpstreamPath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	if path[0] != '/' {
		path = "/" + path
	}
	return path
}

func openAPIExtensionString(extensions map[string]interface{}, key string) (string, bool, error) {
	if len(extensions) == 0 {
		return "", false, nil
	}
	value, ok := extensions[key]
	if !ok || value == nil {
		return "", false, nil
	}
	switch typedValue := value.(type) {
	case string:
		return typedValue, true, nil
	case stdjson.RawMessage:
		return stringFromOpenAPIExtensionBytes(key, typedValue)
	case []byte:
		return stringFromOpenAPIExtensionBytes(key, typedValue)
	default:
		return "", true, fmt.Errorf("%s must be a string", key)
	}
}

func openAPIExtensionInt(extensions map[string]interface{}, key string) (int64, bool, error) {
	if len(extensions) == 0 {
		return 0, false, nil
	}
	value, ok := extensions[key]
	if !ok || value == nil {
		return 0, false, nil
	}
	switch typedValue := value.(type) {
	case int:
		return int64(typedValue), true, nil
	case int64:
		return typedValue, true, nil
	case float64:
		return int64(typedValue), true, nil
	case string:
		parsed, err := strconv.ParseInt(strings.TrimSpace(typedValue), 10, 64)
		if err != nil {
			return 0, true, fmt.Errorf("%s must be an integer", key)
		}
		return parsed, true, nil
	case stdjson.RawMessage:
		return intFromOpenAPIExtensionBytes(key, typedValue)
	case []byte:
		return intFromOpenAPIExtensionBytes(key, typedValue)
	default:
		return 0, true, fmt.Errorf("%s must be an integer", key)
	}
}

func intFromOpenAPIExtensionBytes(key string, value []byte) (int64, bool, error) {
	var decoded int64
	if err := stdjson.Unmarshal(value, &decoded); err == nil {
		return decoded, true, nil
	}
	var decodedString string
	if err := stdjson.Unmarshal(value, &decodedString); err == nil {
		parsed, parseErr := strconv.ParseInt(strings.TrimSpace(decodedString), 10, 64)
		if parseErr != nil {
			return 0, true, fmt.Errorf("%s must be an integer", key)
		}
		return parsed, true, nil
	}
	return 0, true, fmt.Errorf("%s must be an integer", key)
}

func stringFromOpenAPIExtensionBytes(key string, value []byte) (string, bool, error) {
	var decoded string
	if err := stdjson.Unmarshal(value, &decoded); err == nil {
		return decoded, true, nil
	}
	if stdjson.Valid(value) {
		return "", true, fmt.Errorf("%s must be a string", key)
	}
	if len(value) == 0 {
		return "", true, nil
	}
	if value[0] == '"' || value[0] == '{' || value[0] == '[' {
		return "", true, fmt.Errorf("%s must be a string", key)
	}
	return string(value), true, nil
}

func selectedIntegrationServerBaseURL(router *openapi3.T, pathItem *openapi3.PathItem, operation *openapi3.Operation) (string, error) {
	if router == nil {
		return "", errors.New("integration specification has no server")
	}
	servers := router.Servers
	if pathItem != nil && len(pathItem.Servers) > 0 {
		servers = pathItem.Servers
	}
	if operation != nil && operation.Servers != nil && len(*operation.Servers) > 0 {
		servers = *operation.Servers
	}
	if len(servers) == 0 || servers[0] == nil {
		return "", errors.New("integration operation has no server")
	}
	server := servers[0]
	// prefer https path over http paths
	if !strings.HasPrefix(server.URL, "https://") {
		for _, apiServer := range servers[1:] {
			if apiServer != nil && strings.HasPrefix(apiServer.URL, "https://") {
				server = apiServer
			}
		}
	}
	names, err := server.ParameterNames()
	if err != nil {
		return "", fmt.Errorf("invalid integration server template: %w", err)
	}
	var replacements []string
	for _, name := range names {
		variable := server.Variables[name]
		if variable == nil || variable.Default == "" {
			return "", fmt.Errorf("integration server variable %q requires a default", name)
		}
		if variable.Enum != nil && !slices.Contains(variable.Enum, variable.Default) {
			return "", fmt.Errorf("integration server variable %q default is outside its enum", name)
		}
		replacements = append(replacements, "{"+name+"}", variable.Default)
	}
	basePath := strings.NewReplacer(replacements...).Replace(server.URL)
	if basePath == "" || strings.ContainsAny(basePath, "{}") {
		return "", errors.New("invalid integration server URL")
	}
	return basePath, nil
}

func createIntegrationMultipartBody(media *openapi3.MediaType, values map[string]interface{}) ([]byte, string, error) {
	if media == nil || media.Schema == nil || media.Schema.Value == nil || !media.Schema.Value.Type.Is("object") {
		return nil, "", errors.New("multipart request body must have an object schema")
	}
	schema := media.Schema.Value
	var fields, files []string
	for name, property := range schema.Properties {
		if property == nil || property.Value == nil {
			return nil, "", fmt.Errorf("multipart field %s has no schema", name)
		}
		if property.Value.Type.Is("string") && property.Value.Format == "binary" {
			files = append(files, name)
		} else {
			fields = append(fields, name)
		}
	}
	sort.Strings(fields)
	sort.Strings(files)
	for _, name := range schema.Required {
		if values[name] == nil {
			return nil, "", fmt.Errorf("multipart field %s is required", name)
		}
	}

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for _, name := range append(fields, files...) {
		value := values[name]
		if value == nil {
			continue
		}
		contentType := ""
		if encoding := media.Encoding[name]; encoding != nil {
			contentType = encoding.ContentType
		}
		var contents []byte
		filename := ""
		if schema.Properties[name].Value.Format == "binary" {
			file, ok := value.(map[string]interface{})
			if !ok {
				return nil, "", fmt.Errorf("multipart field %s must be a Daptin file object", name)
			}
			filename, _ = file["name"].(string)
			encoded, hasContent := file["file"].(string)
			if filename == "" || !hasContent || strings.ContainsAny(filename, "/\\\r\n") {
				return nil, "", fmt.Errorf("multipart field %s requires a valid name and file", name)
			}
			var err error
			contents, err = decodeCloudStoreFileContent(encoded)
			if err != nil {
				return nil, "", fmt.Errorf("multipart field %s has invalid file content: %w", name, err)
			}
			if fileType, ok := file["type"].(string); ok && fileType != "" {
				contentType = fileType
			} else if strings.HasPrefix(strings.ToLower(encoded), "data:") {
				if header, _, ok := strings.Cut(encoded[5:], ","); ok {
					contentType = header[:len(header)-len(";base64")]
				}
			}
			if contentType == "" {
				contentType = "application/octet-stream"
			}
		} else if schema.Properties[name].Value.Type.Is("object") || schema.Properties[name].Value.Type.Is("array") {
			var err error
			contents, err = stdjson.Marshal(value)
			if err != nil {
				return nil, "", fmt.Errorf("multipart field %s: %w", name, err)
			}
			if contentType == "" {
				contentType = "application/json"
			}
		} else {
			contents = []byte(fmt.Sprint(value))
			if contentType == "" {
				contentType = "text/plain"
			}
		}
		if _, _, err := mime.ParseMediaType(contentType); err != nil {
			return nil, "", fmt.Errorf("multipart field %s has invalid content type: %w", name, err)
		}
		params := map[string]string{"name": name}
		if filename != "" {
			params["filename"] = filename
		}
		disposition := mime.FormatMediaType("form-data", params)
		if disposition == "" {
			return nil, "", fmt.Errorf("multipart field %s has invalid name or filename", name)
		}
		header := textproto.MIMEHeader{
			"Content-Disposition": {disposition},
			"Content-Type":        {contentType},
		}
		part, err := writer.CreatePart(header)
		if err != nil {
			return nil, "", err
		}
		if _, err := part.Write(contents); err != nil {
			return nil, "", err
		}
	}
	if err := writer.Close(); err != nil {
		return nil, "", err
	}
	return body.Bytes(), writer.FormDataContentType(), nil
}

func integrationOperationURL(basePath, requestPath string, input map[string]interface{}) (*url.URL, error) {
	base, err := url.Parse(basePath)
	if err != nil || base.Scheme == "" || base.Hostname() == "" || base.User != nil || base.Fragment != "" || base.Opaque != "" {
		return nil, errors.New("invalid integration server URL")
	}
	if requestPath != "" && !strings.HasPrefix(requestPath, "/") {
		requestPath = "/" + requestPath
	}

	requestPath, requestQuery, hasQuery := strings.Cut(requestPath, "?")
	if integrationURLParameter.MatchString(requestQuery) {
		return nil, errors.New("integration URL templates require query parameters to be declared separately")
	}
	var inputErr error
	requestPath = integrationURLParameter.ReplaceAllStringFunc(requestPath, func(placeholder string) string {
		name := placeholder[1 : len(placeholder)-1]
		value, valid := input[name].(string)
		if !valid || strings.TrimSpace(value) == "" {
			inputErr = api2go.NewHTTPError(nil, fmt.Sprintf("missing integration parameter: %s", name), http.StatusBadRequest)
			return ""
		}
		return url.PathEscape(value)
	})
	if inputErr != nil {
		return nil, inputErr
	}

	targetURL := base.Scheme + "://" + base.Host + strings.TrimSuffix(base.EscapedPath(), "/") + requestPath
	if hasQuery {
		targetURL += "?" + requestQuery
	}
	target, err := url.Parse(targetURL)
	if err != nil || target.Fragment != "" || !sameIntegrationOrigin(base, target) {
		return nil, errors.New("invalid integration operation URL")
	}
	if target.RawQuery == "" {
		target.RawQuery = base.RawQuery
	} else if base.RawQuery != "" {
		target.RawQuery = base.RawQuery + "&" + target.RawQuery
	}
	target.ForceQuery = target.ForceQuery || base.ForceQuery
	return target, nil
}

func sameIntegrationOrigin(base, target *url.URL) bool {
	port := func(u *url.URL) string {
		if explicit := u.Port(); explicit != "" {
			return explicit
		}
		switch u.Scheme {
		case "http", "ws":
			return "80"
		case "https", "wss":
			return "443"
		default:
			return ""
		}
	}
	return target.User == nil && target.Opaque == "" &&
		base.Scheme == target.Scheme && strings.EqualFold(base.Hostname(), target.Hostname()) && port(base) == port(target)
}

func checkIntegrationRedirect(request *http.Request, via []*http.Request) error {
	if !sameIntegrationOrigin(via[0].URL, request.URL) {
		return errors.New("integration redirect changed the upstream origin")
	}
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	return nil
}

func createGraphQLIntegrationRequestBody(
	router *openapi3.T,
	operation *openapi3.Operation,
	transportConfig integrationTransportConfig,
	inFieldMap map[string]interface{},
	protectedHeaders map[string]bool,
	protectedQueryParams map[string]bool,
) (map[string]interface{}, error) {
	variables, err := createIntegrationOperationVariables(router, operation, inFieldMap, protectedHeaders, protectedQueryParams)
	if err != nil {
		return nil, err
	}
	body := map[string]interface{}{
		"query":     transportConfig.GraphQLDocument,
		"variables": variables,
	}
	if transportConfig.GraphQLOperationName != "" {
		body["operationName"] = transportConfig.GraphQLOperationName
	}
	return body, nil
}

func createIntegrationOperationVariables(
	router *openapi3.T,
	operation *openapi3.Operation,
	inFieldMap map[string]interface{},
	protectedHeaders map[string]bool,
	protectedQueryParams map[string]bool,
) (map[string]interface{}, error) {
	variables := make(map[string]interface{})
	if operation == nil {
		return variables, nil
	}
	if operation.RequestBody != nil && operation.RequestBody.Value != nil {
		if requestBody, err := createVariablesFromIntegrationRequestBody(operation.RequestBody.Value, inFieldMap); err != nil {
			return nil, err
		} else if requestBody != nil {
			if requestBodyMap, ok := requestBody.(map[string]interface{}); ok {
				for key, value := range requestBodyMap {
					if !isIntegrationRuntimeInputKey(key) {
						variables[key] = value
					}
				}
			} else {
				variables["body"] = requestBody
			}
		}
	}
	for _, parameterRef := range operation.Parameters {
		if parameterRef == nil || parameterRef.Value == nil {
			continue
		}
		parameter := parameterRef.Value
		if isIntegrationRuntimeParameter(router, parameter, protectedHeaders, protectedQueryParams) {
			continue
		}
		value, ok := inFieldMap[parameter.Name]
		if !ok || value == nil {
			continue
		}
		if parameter.Schema != nil && parameter.Schema.Value != nil {
			convertedValue, err := CreateRequestBody(ModeRequest, "application/json", parameter.Name, parameter.Schema.Value, inFieldMap)
			if err != nil {
				return nil, err
			}
			if convertedValue != nil {
				value = convertedValue
			}
		}
		variables[parameter.Name] = value
	}
	return variables, nil
}

func createVariablesFromIntegrationRequestBody(requestBody *openapi3.RequestBody, inFieldMap map[string]interface{}) (interface{}, error) {
	if requestBody == nil {
		return nil, nil
	}
	if jsonMedia := requestBody.Content.Get("application/json"); jsonMedia != nil {
		return CreateIntegrationRequestBodyFromSchemaRef(ModeRequest, "application/json", jsonMedia.Schema, inFieldMap)
	}
	for mediaType, media := range requestBody.Content {
		if media == nil {
			continue
		}
		return CreateIntegrationRequestBodyFromSchemaRef(ModeRequest, mediaType, media.Schema, inFieldMap)
	}
	return nil, nil
}

func isIntegrationRuntimeParameter(
	router *openapi3.T,
	parameter *openapi3.Parameter,
	protectedHeaders map[string]bool,
	protectedQueryParams map[string]bool,
) bool {
	if parameter == nil || isIntegrationRuntimeInputKey(parameter.Name) {
		return true
	}
	switch strings.ToLower(parameter.In) {
	case "header":
		if protectedHeaders[strings.ToLower(parameter.Name)] || strings.EqualFold(parameter.Name, "authorization") {
			return true
		}
	case "query":
		if protectedQueryParams[parameter.Name] {
			return true
		}
	}
	if router == nil || router.Components == nil {
		return false
	}
	for _, securityRef := range router.Components.SecuritySchemes {
		if securityRef == nil || securityRef.Value == nil {
			continue
		}
		scheme := securityRef.Value
		if scheme.Type == "apiKey" && strings.EqualFold(scheme.In, parameter.In) && strings.EqualFold(scheme.Name, parameter.Name) {
			return true
		}
	}
	return false
}

func isIntegrationRuntimeInputKey(key string) bool {
	switch key {
	case "oauth_token_id", "credential_id", "sessionUser", "httpRequest", "httpRequestHeaders":
		return true
	default:
		return false
	}
}

func newIntegrationTransportAuth() integrationTransportAuth {
	return integrationTransportAuth{
		ProtectedHeaders:     make(map[string]bool),
		ProtectedQueryParams: make(map[string]bool),
		Headers:              make(map[string]string),
		QueryParams:          make(map[string]interface{}),
	}
}

func (d *integrationActionPerformer) resolveIntegrationTransportAuth(
	operation *openapi3.Operation,
	inFieldMap map[string]interface{},
	transaction *sqlx.Tx,
) (integrationTransportAuth, error) {
	empty := newIntegrationTransportAuth()
	usage, err := resource.IntegrationOperationAuthenticationUsage(d.router, operation, d.integration.AuthenticationType)
	if err != nil {
		return empty, err
	}
	if !usage.UsesAuthentication {
		return empty, nil
	}

	authType := strings.ToLower(d.integration.AuthenticationType)
	requirements := resource.EffectiveIntegrationSecurityRequirements(d.router, operation)
	var credential *dbresourceinterface.Credential
	var oauthHeader map[string]string
	var selectorPresent bool

	switch authType {
	case "oauth2":
		selectorPresent = daptinid.InterfaceToDIR(inFieldMap["oauth_token_id"]) != daptinid.NullReferenceId
	case "custom_credentials":
		credentialID := daptinid.InterfaceToDIR(inFieldMap["credential_id"])
		selectorPresent = credentialID != daptinid.NullReferenceId
	default:
		return empty, fmt.Errorf("integration authentication_type [%s] is not supported; use oauth2 or custom_credentials", d.integration.AuthenticationType)
	}
	if !selectorPresent {
		if !usage.RequiresAuthentication {
			return empty, nil
		}
		if authType == "oauth2" {
			return empty, errors.New("oauth_token_id is required for oauth2 integration execution")
		}
		return empty, errors.New("credential_id is required for custom credential integration execution")
	}

	decryptedSpec, err := resource.Decrypt(d.encryptionSecret, d.integration.AuthenticationSpecification)
	if err != nil {
		return empty, fmt.Errorf("failed to decrypt integration authentication specification: %w", err)
	}
	authKeys := make(map[string]interface{})
	if err := json.Unmarshal([]byte(decryptedSpec), &authKeys); err != nil {
		return empty, fmt.Errorf("failed to parse integration authentication specification: %w", err)
	}

	switch authType {
	case "oauth2":
		oauthHeader, err = d.oauth2AuthorizationHeader(inFieldMap, authKeys, transaction)
		if err != nil {
			return empty, err
		}
	case "custom_credentials":
		sessionUser := integrationExecutionSessionUser(inFieldMap)
		if sessionUser == nil {
			return empty, errors.New("custom credential integration execution requires an authenticated user")
		}
		credentialID := daptinid.InterfaceToDIR(inFieldMap["credential_id"])
		credential, err = d.cruds["credential"].GetCredentialByReferenceIdForIntegrationExecution(credentialID, sessionUser, transaction)
		if err != nil {
			return empty, err
		}
	}

	var schemes openapi3.SecuritySchemes
	if d.router.Components != nil {
		schemes = d.router.Components.SecuritySchemes
	}
	var lastErr error
	for _, requirement := range requirements {
		if len(requirement) == 0 {
			continue
		}
		supported, requirementErr := resource.IntegrationSecurityRequirementSupported(authType, requirement, schemes)
		if requirementErr != nil {
			return empty, requirementErr
		}
		if !supported {
			continue
		}

		candidate := newIntegrationTransportAuth()
		schemeNames := make([]string, 0, len(requirement))
		for schemeName := range requirement {
			schemeNames = append(schemeNames, schemeName)
		}
		sort.Strings(schemeNames)
		complete := true
		for _, schemeName := range schemeNames {
			scheme := schemes[schemeName].Value
			var part integrationTransportAuth
			switch authType {
			case "oauth2":
				part = newIntegrationTransportAuth()
				for key, value := range oauthHeader {
					part.Headers[key] = value
				}
				part.ProtectedHeaders["authorization"] = true
			case "custom_credentials":
				part, requirementErr = customCredentialTransportAuth(credential, authKeys, scheme)
			}
			if requirementErr != nil {
				lastErr = requirementErr
				complete = false
				break
			}
			if requirementErr = mergeIntegrationTransportAuth(&candidate, part); requirementErr != nil {
				lastErr = requirementErr
				complete = false
				break
			}
		}
		if complete {
			return candidate, nil
		}
	}
	if lastErr != nil {
		return empty, lastErr
	}
	return empty, fmt.Errorf("no OpenAPI security requirement can be satisfied by integration authentication_type [%s]", d.integration.AuthenticationType)
}

func mergeIntegrationTransportAuth(target *integrationTransportAuth, source integrationTransportAuth) error {
	for key, value := range source.Headers {
		existingKey := ""
		for candidate := range target.Headers {
			if strings.EqualFold(candidate, key) {
				existingKey = candidate
				break
			}
		}
		if existingKey == "" {
			target.Headers[key] = value
			continue
		}
		if strings.EqualFold(key, "cookie") {
			merged, err := mergeIntegrationCookieHeaders(target.Headers[existingKey], value)
			if err != nil {
				return err
			}
			target.Headers[existingKey] = merged
			continue
		}
		if target.Headers[existingKey] == value {
			continue
		}
		return fmt.Errorf("OpenAPI security schemes produce conflicting header [%s]", key)
	}
	for key, value := range source.QueryParams {
		if existing, ok := target.QueryParams[key]; ok {
			if !reflect.DeepEqual(existing, value) {
				return fmt.Errorf("OpenAPI security schemes produce conflicting query parameter [%s]", key)
			}
			continue
		}
		target.QueryParams[key] = value
	}
	mergeStringBoolMaps(target.ProtectedHeaders, source.ProtectedHeaders)
	mergeStringBoolMaps(target.ProtectedQueryParams, source.ProtectedQueryParams)
	return nil
}

func mergeIntegrationCookieHeaders(first string, second string) (string, error) {
	values := make(map[string]string)
	ordered := make([]string, 0)
	for _, header := range []string{first, second} {
		for _, part := range strings.Split(header, ";") {
			name, value, ok := strings.Cut(strings.TrimSpace(part), "=")
			if !ok || name == "" {
				return "", errors.New("OpenAPI security scheme produced an invalid cookie")
			}
			if existing, exists := values[name]; exists {
				if existing != value {
					return "", fmt.Errorf("OpenAPI security schemes produce conflicting cookie [%s]", name)
				}
				continue
			}
			values[name] = value
			ordered = append(ordered, name+"="+value)
		}
	}
	return strings.Join(ordered, "; "), nil
}

func executeWebSocketIntegrationTransport(
	ctx context.Context,
	requestURL string,
	operation *openapi3.Operation,
	transportConfig integrationTransportConfig,
	inFieldMap map[string]interface{},
	auth integrationTransportAuth,
) (map[string]interface{}, int, error) {
	websocketURL, err := websocketURLFromIntegrationURL(requestURL, auth.QueryParams)
	if err != nil {
		return nil, 0, err
	}
	header := http.Header{}
	for key, value := range auth.Headers {
		header.Set(key, value)
	}
	dialer := gorillawebsocket.Dialer{HandshakeTimeout: transportConfig.Timeout}
	conn, _, err := dialer.DialContext(ctx, websocketURL, header)
	if err != nil {
		return nil, 0, err
	}
	defer conn.Close()
	stopCancellation := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopCancellation()
	deadline, _ := ctx.Deadline()

	message, err := createWebSocketIntegrationMessage(operation, transportConfig, inFieldMap, auth)
	if err != nil {
		return nil, 0, err
	}
	if err := conn.SetWriteDeadline(deadline); err != nil {
		return nil, 0, err
	}
	if err := conn.WriteJSON(message); err != nil {
		return nil, 0, err
	}
	if err := conn.SetReadDeadline(deadline); err != nil {
		return nil, 0, err
	}
	_, responseBytes, err := conn.ReadMessage()
	if err != nil {
		return nil, 0, err
	}
	response := map[string]interface{}{}
	if err := json.Unmarshal(responseBytes, &response); err != nil {
		response["body"] = string(responseBytes)
	}
	if transportConfig.WebSocketResponseSelector != "" {
		selected, ok := selectIntegrationResponseValue(response, transportConfig.WebSocketResponseSelector)
		if !ok {
			return nil, 0, fmt.Errorf("websocket response selector [%s] did not match response", transportConfig.WebSocketResponseSelector)
		}
		response = map[string]interface{}{"value": selected}
	}
	return response, http.StatusOK, nil
}

func websocketURLFromIntegrationURL(requestURL string, queryParams map[string]interface{}) (string, error) {
	parsedURL, err := url.Parse(requestURL)
	if err != nil {
		return "", err
	}
	switch parsedURL.Scheme {
	case "http":
		parsedURL.Scheme = "ws"
	case "https":
		parsedURL.Scheme = "wss"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("websocket integration requires http, https, ws, or wss server URL, got [%s]", parsedURL.Scheme)
	}
	query := parsedURL.Query()
	for key, value := range queryParams {
		query.Set(key, fmt.Sprintf("%v", value))
	}
	parsedURL.RawQuery = query.Encode()
	return parsedURL.String(), nil
}

func createWebSocketIntegrationMessage(operation *openapi3.Operation, transportConfig integrationTransportConfig, inFieldMap map[string]interface{}, auth integrationTransportAuth) (interface{}, error) {
	variables, err := createIntegrationOperationVariables(nil, operation, inFieldMap, auth.ProtectedHeaders, auth.ProtectedQueryParams)
	if err != nil {
		return nil, err
	}
	template := strings.TrimSpace(transportConfig.WebSocketMessageTemplate)
	if template == "" {
		return variables, nil
	}
	evaluated, err := resource.EvaluateString(template, variables)
	if err != nil {
		return nil, err
	}
	if evaluatedString, ok := evaluated.(string); ok {
		var jsonMessage interface{}
		if err := json.Unmarshal([]byte(evaluatedString), &jsonMessage); err == nil {
			return jsonMessage, nil
		}
		return evaluatedString, nil
	}
	return evaluated, nil
}

func selectIntegrationResponseValue(response map[string]interface{}, selector string) (interface{}, bool) {
	selector = strings.TrimSpace(selector)
	if selector == "" {
		return response, true
	}
	var current interface{} = response
	for _, part := range strings.Split(selector, ".") {
		currentMap, ok := current.(map[string]interface{})
		if !ok {
			return nil, false
		}
		current, ok = currentMap[part]
		if !ok {
			return nil, false
		}
	}
	return current, true
}

func executeGRPCIntegrationTransport(
	ctx context.Context,
	basePath string,
	operation *openapi3.Operation,
	transportConfig integrationTransportConfig,
	inFieldMap map[string]interface{},
	auth integrationTransportAuth,
) (map[string]interface{}, int, error) {
	target, secure, err := grpcTargetFromIntegrationBaseURL(basePath)
	if err != nil {
		return nil, 0, err
	}
	dialOptions := []grpc.DialOption{}
	if secure {
		dialOptions = append(dialOptions, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{})))
	} else {
		dialOptions = append(dialOptions, grpc.WithTransportCredentials(insecure.NewCredentials()))
	}
	conn, err := grpc.DialContext(ctx, target, dialOptions...)
	if err != nil {
		return nil, 0, err
	}
	defer conn.Close()

	if len(auth.Headers) > 0 {
		md := metadata.MD{}
		for key, value := range auth.Headers {
			md.Append(strings.ToLower(key), value)
		}
		ctx = metadata.NewOutgoingContext(ctx, md)
	}
	files, err := grpcDescriptorFiles(ctx, conn, transportConfig)
	if err != nil {
		return nil, 0, err
	}
	methodDescriptor, err := grpcMethodDescriptor(files, transportConfig)
	if err != nil {
		return nil, 0, err
	}
	variables, err := createIntegrationOperationVariables(nil, operation, inFieldMap, auth.ProtectedHeaders, auth.ProtectedQueryParams)
	if err != nil {
		return nil, 0, err
	}
	inputMessage := dynamicpb.NewMessage(methodDescriptor.Input())
	inputJSON, err := json.Marshal(variables)
	if err != nil {
		return nil, 0, err
	}
	if err := protojson.Unmarshal(inputJSON, inputMessage); err != nil {
		return nil, 0, err
	}
	outputMessage := dynamicpb.NewMessage(methodDescriptor.Output())
	fullMethodName := fmt.Sprintf("/%s/%s", transportConfig.GRPCService, methodDescriptor.Name())
	if err := conn.Invoke(ctx, fullMethodName, inputMessage, outputMessage); err != nil {
		return nil, 0, err
	}
	responseJSON, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(outputMessage)
	if err != nil {
		return nil, 0, err
	}
	response := map[string]interface{}{}
	if err := json.Unmarshal(responseJSON, &response); err != nil {
		return nil, 0, err
	}
	return response, http.StatusOK, nil
}

func grpcTargetFromIntegrationBaseURL(basePath string) (string, bool, error) {
	parsedURL, err := url.Parse(basePath)
	if err != nil {
		return "", false, err
	}
	if parsedURL.Scheme == "" {
		return basePath, false, nil
	}
	switch parsedURL.Scheme {
	case "http":
		return parsedURL.Host, false, nil
	case "https":
		return parsedURL.Host, true, nil
	default:
		return "", false, fmt.Errorf("grpc integration requires http or https server URL, got [%s]", parsedURL.Scheme)
	}
}

func grpcDescriptorFiles(ctx context.Context, conn *grpc.ClientConn, transportConfig integrationTransportConfig) (*protoregistryFiles, error) {
	if transportConfig.GRPCDescriptorBase64 != "" {
		descriptorBytes, err := base64.StdEncoding.DecodeString(transportConfig.GRPCDescriptorBase64)
		if err != nil {
			return nil, err
		}
		descriptorSet := &descriptorpb.FileDescriptorSet{}
		if err := proto.Unmarshal(descriptorBytes, descriptorSet); err != nil {
			return nil, err
		}
		files, err := protodesc.NewFiles(descriptorSet)
		if err != nil {
			return nil, err
		}
		return &protoregistryFiles{files: files}, nil
	}
	descriptorSet, err := grpcDescriptorSetFromReflection(ctx, conn, transportConfig.GRPCService)
	if err != nil {
		return nil, err
	}
	files, err := protodesc.NewFiles(descriptorSet)
	if err != nil {
		return nil, err
	}
	return &protoregistryFiles{files: files}, nil
}

type protoregistryFiles struct {
	files *protoregistry.Files
}

func grpcMethodDescriptor(files *protoregistryFiles, transportConfig integrationTransportConfig) (protoreflect.MethodDescriptor, error) {
	serviceDescriptor, err := files.files.FindDescriptorByName(protoreflect.FullName(transportConfig.GRPCService))
	if err != nil {
		return nil, err
	}
	service, ok := serviceDescriptor.(protoreflect.ServiceDescriptor)
	if !ok {
		return nil, fmt.Errorf("[%s] is not a grpc service", transportConfig.GRPCService)
	}
	methodName := protoreflect.Name(transportConfig.GRPCMethod)
	methodDescriptor := service.Methods().ByName(methodName)
	if methodDescriptor == nil {
		return nil, fmt.Errorf("grpc method [%s] was not found in service [%s]", transportConfig.GRPCMethod, transportConfig.GRPCService)
	}
	if methodDescriptor.IsStreamingClient() || methodDescriptor.IsStreamingServer() {
		return nil, fmt.Errorf("grpc streaming method [%s] is not supported", transportConfig.GRPCMethod)
	}
	return methodDescriptor, nil
}

func grpcDescriptorSetFromReflection(ctx context.Context, conn *grpc.ClientConn, symbol string) (*descriptorpb.FileDescriptorSet, error) {
	client := reflectionv1alpha.NewServerReflectionClient(conn)
	stream, err := client.ServerReflectionInfo(ctx)
	if err != nil {
		return nil, err
	}
	if err := stream.Send(&reflectionv1alpha.ServerReflectionRequest{
		MessageRequest: &reflectionv1alpha.ServerReflectionRequest_FileContainingSymbol{
			FileContainingSymbol: symbol,
		},
	}); err != nil {
		return nil, err
	}
	response, err := stream.Recv()
	if err != nil {
		return nil, err
	}
	fileResponse := response.GetFileDescriptorResponse()
	if fileResponse == nil {
		return nil, fmt.Errorf("grpc reflection did not return descriptors for [%s]", symbol)
	}
	descriptorSet := &descriptorpb.FileDescriptorSet{}
	for _, fileBytes := range fileResponse.FileDescriptorProto {
		fileDescriptor := &descriptorpb.FileDescriptorProto{}
		if err := proto.Unmarshal(fileBytes, fileDescriptor); err != nil {
			return nil, err
		}
		descriptorSet.File = append(descriptorSet.File, fileDescriptor)
	}
	return descriptorSet, nil
}

func (d *integrationActionPerformer) oauth2AuthorizationHeader(
	inFieldMap map[string]interface{},
	authKeys map[string]interface{},
	transaction *sqlx.Tx,
) (map[string]string, error) {
	oauthTokenId := daptinid.InterfaceToDIR(inFieldMap["oauth_token_id"])
	if oauthTokenId == daptinid.NullReferenceId {
		return nil, errors.New("oauth_token_id is required for oauth2 integration execution")
	}
	oauthConnectId := daptinid.InterfaceToDIR(authKeys["oauth_connect_id"])
	sessionUser := integrationExecutionSessionUser(inFieldMap)
	if sessionUser == nil {
		return nil, errors.New("oauth2 integration execution requires an authenticated user")
	}
	if err := d.cruds["oauth_token"].ValidateOAuthTokenForIntegrationExecution(oauthTokenId, sessionUser.UserId, oauthConnectId, transaction); err != nil {
		return nil, err
	}
	return d.oauth2HeaderForTokenReference(oauthTokenId, transaction)
}

func (d *integrationActionPerformer) oauth2HeaderForTokenReference(oauthTokenId daptinid.DaptinReferenceId, transaction *sqlx.Tx) (map[string]string, error) {
	oauthToken, _, err := d.cruds["oauth_token"].GetTokenByTokenReferenceId(oauthTokenId, transaction)
	if err != nil {
		return nil, err
	}

	return map[string]string{
		"Authorization": "Bearer " + oauthToken.AccessToken,
	}, nil
}

func customCredentialTransportAuth(
	credential *dbresourceinterface.Credential,
	authKeys map[string]interface{},
	securityScheme *openapi3.SecurityScheme,
) (integrationTransportAuth, error) {
	auth := newIntegrationTransportAuth()
	if credential == nil {
		return auth, errors.New("credential is not available")
	}

	scheme := ""
	if securityScheme != nil {
		if securityScheme.Type == "http" {
			scheme = strings.ToLower(securityScheme.Scheme)
		}
	} else {
		scheme = strings.ToLower(stringValue(authKeys["scheme"]))
	}

	switch scheme {
	case "basic":
		usernameField := stringValue(authKeys["username_field"])
		if usernameField == "" {
			usernameField = "username"
		}
		passwordField := stringValue(authKeys["password_field"])
		if passwordField == "" {
			passwordField = "password"
		}
		username, ok := credential.DataMap[usernameField].(string)
		if !ok || username == "" {
			return auth, fmt.Errorf("credential is missing [%s]", usernameField)
		}
		password, ok := credential.DataMap[passwordField].(string)
		if !ok || password == "" {
			return auth, fmt.Errorf("credential is missing [%s]", passwordField)
		}
		header := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("%s:%s", username, password)))
		auth.Headers["Authorization"] = "Basic " + header
		auth.ProtectedHeaders["authorization"] = true
		return auth, nil

	case "bearer":
		tokenField := stringValue(authKeys["token_field"])
		if tokenField == "" {
			tokenField = "token"
		}
		token, ok := credential.DataMap[tokenField].(string)
		if !ok || token == "" {
			return auth, fmt.Errorf("credential is missing [%s]", tokenField)
		}
		auth.Headers["Authorization"] = "Bearer " + token
		auth.ProtectedHeaders["authorization"] = true
		return auth, nil
	}

	keyLocation := ""
	keyName := ""
	if securityScheme != nil && securityScheme.Type == "apiKey" {
		keyLocation = strings.ToLower(securityScheme.In)
		keyName = securityScheme.Name
	} else {
		keyLocation = strings.ToLower(stringValue(authKeys["in"]))
		keyName = stringValue(authKeys["name"])
	}
	valueField := stringValue(authKeys["value_field"])
	if valueField == "" {
		valueField = keyName
	}
	if keyLocation == "" || keyName == "" || valueField == "" {
		return auth, errors.New("custom credential authentication_specification must define either scheme or api key placement")
	}

	value, ok := credential.DataMap[valueField].(string)
	if !ok || value == "" {
		return auth, fmt.Errorf("credential is missing [%s]", valueField)
	}

	switch keyLocation {
	case "header":
		auth.Headers[keyName] = value
		auth.ProtectedHeaders[strings.ToLower(keyName)] = true
		return auth, nil
	case "query":
		auth.QueryParams[keyName] = value
		auth.ProtectedQueryParams[keyName] = true
		return auth, nil
	case "cookie":
		auth.Headers["Cookie"] = fmt.Sprintf("%s=%s", keyName, value)
		auth.ProtectedHeaders["cookie"] = true
		return auth, nil
	}

	return auth, fmt.Errorf("unsupported custom credential location [%s]", keyLocation)
}

func stringValue(val interface{}) string {
	str, _ := val.(string)
	return str
}

func integrationExecutionSessionUser(inFieldMap map[string]interface{}) *auth.SessionUser {
	sessionUser, _ := inFieldMap["sessionUser"].(*auth.SessionUser)
	return sessionUser
}

func mergeStringBoolMaps(target map[string]bool, source map[string]bool) {
	for key, val := range source {
		target[key] = val
	}
}

var integrationURLParameter = regexp.MustCompile(`\{([^}]+)\}`)

func GetParametersNames(s string) ([]string, error) {
	ret := make([]string, 0)
	matches := integrationURLParameter.FindAllStringSubmatch(s, -1)

	for _, match := range matches {
		ret = append(ret, match[1])
	}
	return ret, nil
}

func CreateIntegrationRequestBody(mode Mode, mediaType string, schema *openapi3.Schema, values map[string]interface{}) (interface{}, error) {
	body, err := CreateRequestBody(mode, mediaType, "", schema, values)
	if err != nil {
		return nil, err
	}
	if body != nil {
		return body, nil
	}
	legacyValues := stripRequestPrefix(values)
	if len(legacyValues) == 0 {
		return nil, nil
	}
	return CreateRequestBody(mode, mediaType, "", schema, legacyValues)
}

func CreateIntegrationRequestBodyFromSchemaRef(mode Mode, mediaType string, schemaRef *openapi3.SchemaRef, values map[string]interface{}) (interface{}, error) {
	if schemaRef == nil {
		if body, ok := values["body"]; ok && body != nil {
			return body, nil
		}
		return nil, nil
	}
	if schemaRef.Value == nil {
		if schemaRef.Ref != "" {
			return nil, fmt.Errorf("not a valid schema: unresolved schema ref %s", schemaRef.Ref)
		}
		if body, ok := values["body"]; ok && body != nil {
			return body, nil
		}
		return nil, nil
	}
	return CreateIntegrationRequestBody(mode, mediaType, schemaRef.Value, values)
}

func stripRequestPrefix(values map[string]interface{}) map[string]interface{} {
	legacyValues := make(map[string]interface{})
	for key, value := range values {
		if key == "request" {
			legacyValues["body"] = value
			continue
		}
		if strings.HasPrefix(key, "request.") {
			legacyValues[strings.TrimPrefix(key, "request.")] = value
		}
	}
	return legacyValues
}

// OpenAPIExample creates an example structure from an OpenAPI 3 schema
// object, which is an extended subset of JSON Schema.
// https://github.com/OAI/OpenAPI-Specification/blob/master/versions/3.0.1.md#schemaObject
func CreateRequestBody(mode Mode, mediaType string, name string, schema *openapi3.Schema, values map[string]interface{}) (interface{}, error) {
	if schema == nil {
		return nil, errors.New("not a valid schema: nil schema")
	}
	if name == "" {
		if body, ok := values["body"]; ok && body != nil {
			return body, nil
		}
	}

	switch {
	case schema.Type.Is("boolean"):
		value, ok := values[name]

		if !ok {
			return nil, nil
		}

		valString, ok := value.(string)

		if ok {
			if strings.ToLower(valString) == "true" {
				return true, nil
			}
		}
		valBool, ok := value.(bool)

		if ok {
			return valBool, nil
		}

		return false, nil
	case schema.Type.Is("number"), schema.Type.Is("integer"):

		value := values[name]
		intValue := int64(0)
		var err error

		if value == nil {
			return value, nil
		}

		switch value.(type) {
		case string:
			intValue, err = strconv.ParseInt(value.(string), 10, 64)
			resource.CheckErr(err, "Failed to parse string value as int [%v]", value)
			return intValue, nil
		default:
			valueInt, ok := values[name].(int64)
			if ok {
				value = float64(valueInt)
			}
		}

		if schema.Type.Is("integer") {
			return int(value.(float64)), nil
		}

		return value, nil
	case schema.Type.Is("string"):
		str := values[name]
		if str == nil {
			return nil, nil
		}

		example := str.(string)
		return example, nil
	case schema.Type.Is("array"), schema.Items != nil:

		val := values[name]

		if val == nil {
			return nil, nil
			//val = []map[string]interface{}{values}
		}

		var ok bool
		var mapVal []map[string]interface{}
		mapVal, ok = val.([]map[string]interface{})
		if !ok {
			arrayVal, ok := val.([]interface{})
			if !ok {
				return []interface{}{}, errors.New(fmt.Sprintf("type not array type [%v]: %v", name, val))
			}
			mapVal = make([]map[string]interface{}, 0)

			for _, row := range arrayVal {

				switch row.(type) {
				case map[string]interface{}:
					mapVal = append(mapVal, row.(map[string]interface{}))
				default:
					mapVal = append(mapVal, map[string]interface{}{
						"": row,
					})
				}

			}
		}

		var items []interface{}

		if schema.Items != nil && schema.Items.Value != nil {

			for _, item := range mapVal {

				ex, err := CreateRequestBody(mode, mediaType, "", schema.Items.Value, item)

				if err != nil {
					return nil, errors.New(fmt.Sprintf("failed to convert item to body: [%v][%v] == %v", name, item, err))
				}

				items = append(items, ex)
			}
		}

		return items, nil
	case schema.Type.Is("object"):
		if len(schema.Properties) == 0 {
			if name == "" {
				value := values["body"]
				if value == nil {
					return nil, nil
				}
				return value, nil
			}
			value := values[name]
			if value == nil {
				return nil, nil
			}
			return value, nil
		}

		newObjectInstance := map[string]interface{}{}
		isEmpty := true

		suffix := name + "."
		if name == "" {
			suffix = ""
		}

		for k, v := range schema.Properties {
			if excludeFromMode(mode, v.Value) {
				continue
			}

			ex, err := CreateRequestBody(mode, mediaType, suffix+k, v.Value, values)
			if err != nil {
				return nil, fmt.Errorf("can't get newObjectInstance for '%s'", k)
			}
			if ex == nil {
				continue
			}

			isEmpty = false
			if mediaType == "application/x-www-form-urlencoded" {

				if v.Value.Type.Is("array") {

					for _, val := range ex.([]interface{}) {

						switch val.(type) {
						case map[string]interface{}:
							mapVal := val.(map[string]interface{})
							for subKey, subVal := range mapVal {
								newObjectInstance[fmt.Sprintf("%s[][%s]", suffix+k, subKey)] = subVal
							}
						default:
							newObjectInstance[fmt.Sprintf("%s[]", suffix+k)] = val
						}
					}
				} else if v.Value.Type.Is("object") {
					if suffix == "" {
						for k1, v := range ex.(map[string]interface{}) {
							newObjectInstance[fmt.Sprintf("%s[%s]", k, k1)] = v
						}
					} else {
						newObjectInstance[fmt.Sprintf("%s[%s]", suffix, k)] = v
					}
				} else {
					newObjectInstance[suffix+k] = ex
				}
			} else {
				newObjectInstance[suffix+k] = ex
			}

		}

		if schema.AdditionalProperties.Schema != nil && schema.AdditionalProperties.Schema.Value != nil {
			addl := schema.AdditionalProperties.Schema.Value

			if !excludeFromMode(mode, addl) {
				ex, err := CreateRequestBody(mode, mediaType, suffix+name, addl, values)
				resource.CheckErr(err, "can't get newObjectInstance for additional properties")
				if ex != nil {
					isEmpty = false
					for k, v := range ex.(map[string]interface{}) {
						newObjectInstance[k] = v
					}
				}
			}
		}
		if schema.AdditionalProperties.Has != nil && *schema.AdditionalProperties.Has {
			valMap, ok := values[name].(map[string]interface{})
			if ok {
				for key, val := range valMap {
					newObjectInstance[key] = val
					isEmpty = false
				}
			}
		}
		composed, err := createComposedRequestBody(mode, mediaType, name, schema, values)
		if err != nil {
			return nil, err
		}
		if composed != nil {
			isEmpty = false
			composedMap, ok := composed.(map[string]interface{})
			if !ok {
				if name == "" {
					return composed, nil
				}
				return nil, fmt.Errorf("can't merge composed request body for '%s'", name)
			}
			for key, val := range composedMap {
				newObjectInstance[key] = val
			}
		}
		if isEmpty {
			return nil, nil
		}

		return newObjectInstance, nil

	case len(schema.OneOf) > 0:
		return createFirstMatchingComposedRequestBody(mode, mediaType, name, schema.OneOf, values, "oneOf")
	case len(schema.AnyOf) > 0:
		return createFirstMatchingComposedRequestBody(mode, mediaType, name, schema.AnyOf, values, "anyOf")
	case len(schema.AllOf) > 0:
		return createMergedComposedRequestBody(mode, mediaType, name, schema.AllOf, values, "allOf")
	}

	return nil, errors.New("not a valid schema")
}

func createComposedRequestBody(mode Mode, mediaType string, name string, schema *openapi3.Schema, values map[string]interface{}) (interface{}, error) {
	if len(schema.AllOf) > 0 {
		return createMergedComposedRequestBody(mode, mediaType, name, schema.AllOf, values, "allOf")
	}
	if len(schema.OneOf) > 0 {
		return createFirstMatchingComposedRequestBody(mode, mediaType, name, schema.OneOf, values, "oneOf")
	}
	if len(schema.AnyOf) > 0 {
		return createFirstMatchingComposedRequestBody(mode, mediaType, name, schema.AnyOf, values, "anyOf")
	}
	return nil, nil
}

func createFirstMatchingComposedRequestBody(mode Mode, mediaType string, name string, schemaRefs openapi3.SchemaRefs, values map[string]interface{}, construct string) (interface{}, error) {
	var lastErr error
	for index, schemaRef := range schemaRefs {
		if schemaRef == nil || schemaRef.Value == nil {
			return nil, fmt.Errorf("not a valid schema: %s branch %d is empty", construct, index)
		}
		value, err := CreateRequestBody(mode, mediaType, name, schemaRef.Value, values)
		if err != nil {
			lastErr = fmt.Errorf("%s branch %d: %w", construct, index, err)
			continue
		}
		if value != nil {
			return value, nil
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, nil
}

func createMergedComposedRequestBody(mode Mode, mediaType string, name string, schemaRefs openapi3.SchemaRefs, values map[string]interface{}, construct string) (interface{}, error) {
	merged := map[string]interface{}{}
	for index, schemaRef := range schemaRefs {
		if schemaRef == nil || schemaRef.Value == nil {
			return nil, fmt.Errorf("not a valid schema: %s branch %d is empty", construct, index)
		}
		value, err := CreateRequestBody(mode, mediaType, name, schemaRef.Value, values)
		if err != nil {
			return nil, fmt.Errorf("%s branch %d: %w", construct, index, err)
		}
		if value == nil {
			continue
		}
		valueMap, ok := value.(map[string]interface{})
		if !ok {
			if len(merged) == 0 {
				return value, nil
			}
			return nil, fmt.Errorf("can't merge non-object %s branch %d", construct, index)
		}
		for key, val := range valueMap {
			merged[key] = val
		}
	}
	if len(merged) == 0 {
		return nil, nil
	}
	return merged, nil
}

// excludeFromMode will exclude a schema if the mode is request and the schema
// is read-only, or if the mode is response and the schema is write only.
func excludeFromMode(mode Mode, schema *openapi3.Schema) bool {
	if schema == nil {
		return true
	}

	if mode == ModeRequest && schema.ReadOnly {
		return true
	} else if mode == ModeResponse && schema.WriteOnly {
		return true
	}

	return false
}

// Create a new action performer for becoming administrator action
func NewIntegrationActionPerformer(integration resource.Integration, initConfig *resource.CmsConfig, cruds map[string]*resource.DbResource, configStore *resource.ConfigStore, transaction *sqlx.Tx) (performer actionresponse.ActionPerformerInterface, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Errorf("Recovered panic while creating integration action performer provider=[%s]: %v", integration.Name, recovered)
			performer = nil
			err = fmt.Errorf("failed to create integration action performer for [%s]: %v", integration.Name, recovered)
		}
	}()
	if cruds["integration"] == nil {
		return nil, errors.New("integration resource is not available")
	}

	yamlBytes := []byte(integration.Specification)
	var router *openapi3.T

	if integration.SpecificationLanguage == "openapiv2" {
		openapiv2Spec := openapi2.T{}
		if integration.SpecificationFormat == "json" {

			err = json.Unmarshal(yamlBytes, &openapiv2Spec)
			if err != nil {
				log.Errorf("Failed to unmarshal json for integration: %v", err)
				return nil, err
			}

		} else if integration.SpecificationFormat == "yaml" {
			err = yaml.Unmarshal(yamlBytes, &openapiv2Spec)
			if err != nil {
				log.Errorf("Failed to unmarshal yaml for integration: %v", err)
				return nil, err
			}

		}
		router, err = openapi2conv.ToV3(&openapiv2Spec)
	} else if integration.SpecificationLanguage == "openapiv3" {
		if integration.SpecificationFormat == "json" {

			err = json.Unmarshal(yamlBytes, &router)
			if err != nil {
				log.Errorf("Failed to unmarshal json for integration: %v", err)
				return nil, err
			}

		} else if integration.SpecificationFormat == "yaml" {
			err = yaml.Unmarshal(yamlBytes, &router)
			if err != nil {
				log.Errorf("Failed to unmarshal yaml for integration: %v", err)
				return nil, err
			}

		}
	}

	// Check if router was successfully parsed
	if router == nil {
		log.Errorf("Failed to parse OpenAPI specification for integration [%s]: specification could not be loaded (language=%s, format=%s)",
			integration.Name, integration.SpecificationLanguage, integration.SpecificationFormat)
		return nil, fmt.Errorf("OpenAPI specification is invalid or could not be parsed for integration [%s]", integration.Name)
	}

	// Resolve references with panic recovery for incomplete/invalid specs
	func() {
		defer func() {
			if r := recover(); r != nil {
				log.Errorf("Failed to resolve OpenAPI references for integration [%s]: %v", integration.Name, r)
				err = fmt.Errorf("OpenAPI specification has invalid or unresolved references: %v", r)
			}
		}()
		err = openapi3.NewLoader().ResolveRefsIn(router, nil)
	}()

	if err != nil {
		log.Errorf("Failed to load swagger spec for integration [%s]: %v", integration.Name, err)
		return nil, err
	}
	if router.Servers == nil || len(router.Servers) == 0 {
		log.Errorf("No servers found in integration spec of [%s]", integration.Name)
	}

	commandMap := make(map[string]*openapi3.Operation)
	pathMap := make(map[string]string)
	methodMap := make(map[string]string)
	count := 0
	for path, pathItem := range router.Paths.Map() {
		if pathItem == nil {
			log.Warnf("Skipping nil path item in integration spec [%s] path=[%s]", integration.Name, path)
			continue
		}
		for method, command := range pathItem.Operations() {
			if command == nil {
				log.Warnf("Skipping nil operation in integration spec [%s] method=[%s] path=[%s]", integration.Name, method, path)
				continue
			}
			count += 1
			operationID := command.OperationID
			if len(operationID) == 0 {
				operationID = method + " " + path
			}
			if _, exists := commandMap[operationID]; exists {
				return nil, fmt.Errorf("duplicate operationId [%s] in integration [%s]", operationID, integration.Name)
			}
			commandMap[operationID] = command
			pathMap[operationID] = path
			methodMap[operationID] = method
			log.Debugf("Mapped integration operation [%s] in [%s]", operationID, integration.Name)
		}
	}
	log.Infof("Registered %d integration actions from [%s]", count, integration.Name)

	encryptionSecret, err := configStore.GetConfigValueFor("encryption.secret", "backend", transaction)
	if err != nil {
		log.Errorf("Failed to get encryption secret from config store: %v", err)
	}

	handler := integrationActionPerformer{
		cruds:            cruds,
		integration:      integration,
		router:           router,
		commandMap:       commandMap,
		pathMap:          pathMap,
		methodMap:        methodMap,
		encryptionSecret: []byte(encryptionSecret),
		runtimeState: func(transaction *sqlx.Tx) (string, bool, error) {
			return cruds["integration"].IntegrationRuntimeState(integration.ReferenceId, transaction)
		},
	}

	return &handler, nil

}

// Public errors must not wrap the raw cause: HTTPError.Error includes it, and
// action, provider and GraphQL callers all serialize that string.
func integrationHTTPUpstreamError(err error, message string) error {
	cause := err
	var requestError *url.Error
	if errors.As(err, &requestError) {
		cause = requestError.Err
	}
	log.Warnf("Integration HTTP upstream failure: %v", cause)
	status := http.StatusBadGateway
	var timeout net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout()) {
		status = http.StatusGatewayTimeout
		message = "integration upstream timed out"
	}
	return api2go.NewHTTPError(nil, message, status)
}

// IntegrationHTTPRejectionResponse adapts the server-created rejection to the
// provider-scoped response contract. Other action surfaces expose only the
// sanitized HTTPError message. This metadata never supplies identity or policy.
func IntegrationHTTPRejectionResponse(err error, provider, operation string) (map[string]interface{}, bool) {
	var failure api2go.HTTPError
	if !errors.As(err, &failure) || failure.Status() < http.StatusBadRequest {
		return nil, false
	}
	for _, detail := range failure.Errors {
		metadata, ok := detail.Meta.(map[string]interface{})
		if !ok || metadata["integration"] != provider || metadata["operation"] != operation {
			continue
		}
		body, ok := metadata["response"].(map[string]interface{})
		if ok {
			return body, true
		}
	}
	return nil, false
}
