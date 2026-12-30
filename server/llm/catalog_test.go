package llm

import (
	"context"
	stdjson "encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/artpar/api2go/v2"
	"github.com/buraksezer/olric"
	olricconfig "github.com/buraksezer/olric/config"
	"github.com/daptin/daptin/server/auth"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/resource"
	"github.com/daptin/daptin/server/statementbuilder"
	"github.com/daptin/daptin/server/table_info"
	gateway "github.com/daptin/llmgateway"
	"github.com/daptin/llmgateway/catalog"
	"github.com/daptin/llmgateway/contract"
	"github.com/doug-martin/goqu/v9"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	_ "github.com/mattn/go-sqlite3"
)

func TestDaptinCatalogUsesCanonicalResourcesAndVersionFingerprint(t *testing.T) {
	database, cruds, olricClient, userReference := newCatalogTestResources(t)
	credentialReference := daptinid.DaptinReferenceId(uuid.New())
	providerReference := daptinid.DaptinReferenceId(uuid.New())
	modelReference := daptinid.DaptinReferenceId(uuid.New())
	deploymentReference := daptinid.DaptinReferenceId(uuid.New())
	tx, err := database.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	owner := &auth.SessionUser{UserId: 1, UserReferenceId: userReference, Groups: auth.GroupPermissionList{{
		GroupReferenceId: cruds["user_account"].AdministratorGroupId,
	}}}
	for _, fixture := range []struct {
		table      string
		attributes map[string]interface{}
	}{
		{"credential", map[string]interface{}{
			"name": "provider-key", "content": `{"api_key":"test-key"}`, "reference_id": credentialReference.String(),
		}},
		{"llm_provider", map[string]interface{}{
			"name": "provider", "provider_type": "openai-compatible", "base_url": "https://example.test/v1",
			"provider_parameters": "{}", "allow_insecure": false, "allow_private_network": false, "enable": true,
			"credential_id": credentialReference.String(), "reference_id": providerReference.String(),
		}},
		{"llm_model", map[string]interface{}{
			"name": "public-model", "operations": `["chat","responses"]`, "capabilities": `{"files":true,"tools":true}`, "routing_strategy": "priority_weighted",
			"fallback_models": `[]`, "default_parameters": `{}`, "unsupported_parameter_policy": "reject", "enable": true,
			"permission": int64(auth.GuestExecute), "reference_id": modelReference.String(),
		}},
		{"llm_deployment", map[string]interface{}{
			"name": "deployment", "llm_model_id": modelReference.String(), "llm_provider_id": providerReference.String(), "upstream_model": "upstream-model",
			"operations": `["chat","responses"]`, "priority": 1, "weight": 2, "request_timeout_ms": 90000,
			"connect_timeout_ms": 10000, "max_concurrency": 8, "rpm": 60, "tpm": 20000,
			"pricing": `{}`, "parameters": `{}`, "health_check": `{}`, "enable": true,
			"reference_id": deploymentReference.String(),
		}},
	} {
		tableName, attributes := fixture.table, fixture.attributes
		requestURL, _ := url.Parse("/" + tableName)
		request := api2go.Request{PlainRequest: (&http.Request{Method: http.MethodPost, URL: requestURL}).WithContext(context.WithValue(context.Background(), "user", owner))}
		if _, createErr := cruds[tableName].CreateWithoutFilter(
			api2go.NewApi2GoModelWithData(tableName, nil, 0, nil, attributes), request, tx,
		); createErr != nil {
			t.Fatalf("create %s through canonical resource path: %v", tableName, createErr)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	references := map[string]daptinid.DaptinReferenceId{
		"credential": credentialReference, "llm_provider": providerReference,
		"llm_model": modelReference, "llm_deployment": deploymentReference,
	}
	update := func(tableName, field string, value interface{}) {
		t.Helper()
		transaction, beginErr := database.Beginx()
		if beginErr != nil {
			t.Fatal(beginErr)
		}
		defer transaction.Rollback()
		requestURL, _ := url.Parse("/" + tableName + "/" + references[tableName].String())
		request := api2go.Request{PlainRequest: (&http.Request{Method: http.MethodPatch, URL: requestURL}).WithContext(context.WithValue(context.Background(), "user", owner))}
		responder, findErr := cruds[tableName].FindOneWithTransaction(references[tableName], request, transaction)
		if findErr != nil {
			t.Fatalf("load %s through canonical resource path: %v", tableName, findErr)
		}
		model, ok := responder.Result().(api2go.Api2GoModel)
		if !ok {
			t.Fatalf("load %s returned %T", tableName, responder.Result())
		}
		model.SetAttributes(map[string]interface{}{field: value})
		if _, updateErr := cruds[tableName].UpdateWithoutFilters(model, request, transaction); updateErr != nil {
			t.Fatalf("update %s.%s through canonical resource path: %v", tableName, field, updateErr)
		}
		if commitErr := transaction.Commit(); commitErr != nil {
			t.Fatal(commitErr)
		}
	}

	source := newTestCatalog(t, cruds)
	document, err := source.Load(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if document.Revision != 1 || len(document.Providers) != 1 || len(document.Models) != 1 || len(document.Deployments) != 1 {
		t.Fatalf("unexpected catalog document: %#v", document)
	}
	if document.Providers[0].SecretRef != credentialReference.String() {
		t.Fatalf("provider secret reference = %q, want %q", document.Providers[0].SecretRef, credentialReference.String())
	}
	deployment := document.Deployments[0]
	if deployment.ModelID != contract.ID(modelReference.String()) || deployment.ProviderID != contract.ID(providerReference.String()) ||
		deployment.Priority != 1 || deployment.Weight != 2 || deployment.MaxConcurrency != 8 {
		t.Fatalf("deployment did not use canonical relation/numeric values: %#v", deployment)
	}
	if _, err := source.Load(context.Background(), document.Revision); !errors.Is(err, catalog.ErrStaleRevision) {
		t.Fatalf("unchanged catalog reload = %v, want stale revision", err)
	}
	for field, value := range map[string]string{
		"health_check": `{"unknown_probe":true}`,
	} {
		update("llm_deployment", field, value)
		if _, err := source.Load(context.Background(), document.Revision); err == nil {
			t.Fatalf("catalog accepted unknown %s field", field)
		}
		update("llm_deployment", field, `{}`)
	}
	update("llm_deployment", "pricing", `{"ocr_pages":500000}`)
	priced, err := source.Load(context.Background(), document.Revision)
	if err != nil || priced.Deployments[0].Pricing.Rates["ocr_pages"] != 500000 {
		t.Fatalf("generic pricing map was not preserved: document=%#v err=%v", priced, err)
	}
	update("llm_deployment", "pricing", `{"ocr_pages":"invalid"}`)
	if _, err := source.Load(context.Background(), document.Revision); err == nil {
		t.Fatal("catalog accepted a non-integer pricing rate")
	}
	update("llm_deployment", "pricing", `{}`)

	update("llm_model", "fallback_models", `["missing-model"]`)
	if _, err := source.Load(context.Background(), document.Revision); err == nil {
		t.Fatal("catalog accepted an unresolved fallback relation")
	}
	update("llm_model", "fallback_models", `[]`)
	update("llm_deployment", "weight", 3)
	reloaded, err := source.Load(context.Background(), document.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Revision <= document.Revision || reloaded.Deployments[0].Weight != 3 {
		t.Fatalf("catalog reload = revision %d deployment %#v", reloaded.Revision, reloaded.Deployments[0])
	}

	clusterClient := newCatalogClusterClient(t, olricClient)
	hostA, err := NewGateway(context.Background(), cruds, clusterClient)
	if err != nil {
		t.Fatal(err)
	}
	hostB, err := NewGateway(context.Background(), cruds, clusterClient)
	if err != nil {
		t.Fatal(err)
	}
	waitForCatalogSubscribers(t, cruds["world"].PubSub, 2)
	initialStatus := hostA.Status()
	if initialStatus.Revision != 1 || !initialStatus.Ready || initialStatus.Degraded {
		t.Fatalf("initial gateway status = %#v", initialStatus)
	}
	if secondStatus := hostB.Status(); secondStatus.Revision != initialStatus.Revision || secondStatus.Ready != initialStatus.Ready ||
		secondStatus.Draining != initialStatus.Draining || secondStatus.Degraded != initialStatus.Degraded ||
		secondStatus.RejectedRevision != initialStatus.RejectedRevision || secondStatus.ReloadStage != initialStatus.ReloadStage {
		t.Fatalf("gateway hosts started with different snapshot state: first %#v, second %#v", initialStatus, secondStatus)
	}

	update("llm_deployment", "weight", 0)
	publishCatalogEvent(t, cruds["world"].PubSub, "llm_deployment")
	for index, host := range []*Gateway{hostA, hostB} {
		rejectedStatus := waitForGatewayStatus(t, host, func(status gateway.Status) bool {
			return status.RejectedRevision > status.Revision
		})
		if rejectedStatus.Revision != initialStatus.Revision || !rejectedStatus.Ready || !rejectedStatus.Degraded ||
			rejectedStatus.ReloadStage != "validate" {
			t.Fatalf("gateway host %d replaced or disabled its active snapshot after a rejected catalog: %#v", index+1, rejectedStatus)
		}
		if err := host.Reload(context.Background()); err == nil || errors.Is(err, catalog.ErrStaleRevision) {
			t.Fatalf("rejected candidate was not retried: %v", err)
		}
	}

	update("llm_deployment", "weight", 4)
	publishCatalogEvent(t, cruds["world"].PubSub, "llm_deployment")
	var recoveredRevision uint64
	for index, host := range []*Gateway{hostA, hostB} {
		recoveredStatus := waitForGatewayStatus(t, host, func(status gateway.Status) bool {
			return status.Revision > initialStatus.Revision && status.RejectedRevision == 0
		})
		if !recoveredStatus.Ready || recoveredStatus.Degraded || recoveredStatus.ReloadStage != "" {
			t.Fatalf("gateway host %d did not recover after a valid catalog event: %#v", index+1, recoveredStatus)
		}
		if recoveredRevision == 0 {
			recoveredRevision = recoveredStatus.Revision
		} else if recoveredStatus.Revision != recoveredRevision {
			t.Fatalf("gateway hosts recovered to different revisions: first %d, second %d", recoveredRevision, recoveredStatus.Revision)
		}
	}
	update("credential", "content", `{"api_key":"rotated-key"}`)
	publishCatalogEvent(t, cruds["world"].PubSub, "credential")
	for index, host := range []*Gateway{hostA, hostB} {
		rotatedStatus := waitForGatewayStatus(t, host, func(status gateway.Status) bool {
			return status.Revision > recoveredRevision
		})
		if !rotatedStatus.Ready || rotatedStatus.Degraded {
			t.Fatalf("credential rotation did not rebuild a ready snapshot on gateway host %d: %#v", index+1, rotatedStatus)
		}
	}
	request := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	response := httptest.NewRecorder()
	hostA.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("model listing status = %d, body = %s", response.Code, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), `"id":"public-model"`) {
		t.Fatalf("guest-executable model missing from listing: %s", response.Body.String())
	}
	if !strings.Contains(response.Body.String(), `"files":true`) || !strings.Contains(response.Body.String(), `"tools":true`) {
		t.Fatalf("model capabilities missing from listing: %s", response.Body.String())
	}
	readyRequest := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	readyResponse := httptest.NewRecorder()
	hostA.Handler().ServeHTTP(readyResponse, readyRequest)
	if readyResponse.Code != http.StatusOK {
		t.Fatalf("ready status = %d, body = %s", readyResponse.Code, readyResponse.Body.String())
	}
	upstreamCancelled := make(chan struct{}, 1)
	upstreamStarted := make(chan struct{}, 1)
	var responsesCalls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/v1/responses" {
			responsesCalls.Add(1)
			var body map[string]interface{}
			if err := stdjson.NewDecoder(request.Body).Decode(&body); err != nil {
				t.Errorf("decode upstream Responses request: %v", err)
				http.Error(response, "invalid request", http.StatusBadRequest)
				return
			}
			input, _ := body["input"].([]interface{})
			tools, _ := body["tools"].([]interface{})
			if len(input) != 1 || len(tools) != 1 {
				t.Errorf("upstream Responses request lost input or tools: %#v", body)
				http.Error(response, "invalid request", http.StatusBadRequest)
				return
			}
			content := input[0].(map[string]interface{})["content"].([]interface{})
			file := content[0].(map[string]interface{})
			tool := tools[0].(map[string]interface{})
			if file["file_data"] != "data:application/pdf;base64,cGRm" || tool["type"] != "web_search" || body["store"] != false {
				t.Errorf("upstream Responses request was not canonical: %#v", body)
				http.Error(response, "invalid request", http.StatusBadRequest)
				return
			}
			response.Header().Set("Content-Type", "application/json")
			_, _ = response.Write([]byte(`{"id":"resp-host","model":"upstream-model","status":"completed","output":[{"type":"web_search_call","id":"ws-host","status":"completed","action":{"type":"search","query":"weather","sources":[{"url":"https://example.test"}]}}],"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}`))
			return
		}
		upstreamStarted <- struct{}{}
		response.Header().Set("Content-Type", "text/event-stream")
		response.WriteHeader(http.StatusOK)
		_, _ = response.Write([]byte("data: {\"id\":\"chatcmpl-cancel\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"upstream-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"partial\"},\"finish_reason\":null}]}\n\n"))
		response.(http.Flusher).Flush()
		<-request.Context().Done()
		upstreamCancelled <- struct{}{}
	}))
	defer upstream.Close()
	streamRevision := hostA.Status().Revision
	update("llm_provider", "base_url", upstream.URL+"/v1")
	update("llm_provider", "allow_insecure", true)
	update("llm_provider", "allow_private_network", true)
	publishCatalogEvent(t, cruds["world"].PubSub, "llm_provider")
	waitForGatewayStatus(t, hostA, func(status gateway.Status) bool { return status.Revision > streamRevision && status.Ready })
	legacyCacheKey := "itr-user_account-1"
	_, _ = resource.OlricCache.Delete(context.Background(), legacyCacheKey)
	if err := resource.OlricCache.Put(context.Background(), legacyCacheKey, userReference, olric.EX(time.Minute)); err != nil {
		t.Fatalf("seed pre-fix reference cache value: %v", err)
	}
	authorizationTransaction, err := database.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	ownerReference, err := cruds["llm_model"].GetIdToReferenceId("user_account", 1, authorizationTransaction)
	if err != nil || ownerReference != userReference {
		_ = authorizationTransaction.Rollback()
		t.Fatalf("canonical model owner lookup = %s, %v; want %s", ownerReference.String(), err, userReference.String())
	}
	modelPermission := cruds["llm_model"].GetObjectPermissionByReferenceId("llm_model", modelReference, authorizationTransaction)
	_ = authorizationTransaction.Rollback()
	if !modelPermission.CanExecute(userReference, owner.Groups, cruds["llm_model"].AdministratorGroupId) {
		t.Fatalf("canonical model owner cannot execute model: permission=%#v user=%s", modelPermission, userReference.String())
	}

	httpGateway := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		request = request.WithContext(context.WithValue(request.Context(), "user", owner))
		hostA.Handler().ServeHTTP(response, request)
	}))
	defer httpGateway.Close()
	responsesRequest, err := http.NewRequest(http.MethodPost, httpGateway.URL+"/v1/responses", strings.NewReader(
		`{"model":"public-model","input":[{"type":"message","role":"user","content":[{"type":"input_file","file_data":"data:application/pdf;base64,cGRm","filename":"brief.pdf"}]}],"tools":[{"type":"web_search"}]}`,
	))
	if err != nil {
		t.Fatal(err)
	}
	responsesRequest.Header.Set("Content-Type", "application/json")
	responsesRequest.Header.Set("X-Request-ID", "host-responses-files-web-search")
	responsesResponse, err := http.DefaultClient.Do(responsesRequest)
	if err != nil {
		t.Fatal(err)
	}
	responsesBody, err := io.ReadAll(responsesResponse.Body)
	_ = responsesResponse.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if responsesResponse.StatusCode != http.StatusOK || !strings.Contains(string(responsesBody), `"type":"web_search_call"`) ||
		!strings.Contains(string(responsesBody), `"sources":[{"url":"https://example.test"}]`) {
		t.Fatalf("Responses files/web-search status=%d body=%s", responsesResponse.StatusCode, responsesBody)
	}
	if responsesCalls.Load() != 1 {
		t.Fatalf("Responses provider calls = %d, want 1", responsesCalls.Load())
	}
	usageTransaction, err := database.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	usageRows, _, err := cruds["api_usage"].GetRowsByWhereClauseWithTransaction(
		"api_usage", nil, usageTransaction, goqu.Ex{"request_id": "host-responses-files-web-search"},
	)
	_ = usageTransaction.Rollback()
	usageOwner := daptinid.NullReferenceId
	if len(usageRows) == 1 {
		usageOwner = daptinid.InterfaceToDIR(usageRows[0]["user_account_id"])
	}
	if err != nil || len(usageRows) != 1 || resource.StringOrEmpty(usageRows[0]["state"]) != "completed" || usageOwner != owner.UserReferenceId {
		t.Fatalf("Responses metering rows=%#v err=%v", usageRows, err)
	}
	guestRequest := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(
		`{"model":"public-model","input":[{"type":"message","role":"user","content":[{"type":"input_file","file_data":"data:application/pdf;base64,cGRm","filename":"brief.pdf"}]}],"tools":[{"type":"web_search"}]}`,
	))
	guestRequest.Header.Set("Content-Type", "application/json")
	guestRequest.Header.Set("X-Request-ID", "guest-host-responses")
	guestResponse := httptest.NewRecorder()
	hostA.Handler().ServeHTTP(guestResponse, guestRequest)
	if guestResponse.Code != http.StatusOK || responsesCalls.Load() != 2 {
		t.Fatalf("guest Responses status=%d provider calls=%d body=%s", guestResponse.Code, responsesCalls.Load(), guestResponse.Body.String())
	}
	guestUsageTransaction, err := database.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	guestAccount, guestErr := cruds["user_account"].GetUserAccountRowByEmailWithTransaction("guest@cms.go", guestUsageTransaction)
	guestUsage, _, usageErr := cruds["api_usage"].GetRowsByWhereClauseWithTransaction(
		"api_usage", nil, guestUsageTransaction, goqu.Ex{"request_id": "guest-host-responses"},
	)
	_ = guestUsageTransaction.Rollback()
	if guestErr != nil || usageErr != nil || len(guestUsage) != 1 ||
		resource.StringOrEmpty(guestUsage[0]["state"]) != "completed" ||
		daptinid.InterfaceToDIR(guestUsage[0]["user_account_id"]) != daptinid.InterfaceToDIR(guestAccount["reference_id"]) {
		t.Fatalf("guest Responses metering rows=%#v guest=%#v errors=%v,%v", guestUsage, guestAccount, guestErr, usageErr)
	}
	responsesRevision := hostA.Status().Revision
	update("llm_model", "capabilities", `{"tools":true}`)
	publishCatalogEvent(t, cruds["world"].PubSub, "llm_model")
	waitForGatewayStatus(t, hostA, func(status gateway.Status) bool { return status.Revision > responsesRevision && status.Ready })
	deniedRequest := responsesRequest.Clone(context.Background())
	deniedRequest.Body, err = responsesRequest.GetBody()
	if err != nil {
		t.Fatal(err)
	}
	deniedResponse, err := http.DefaultClient.Do(deniedRequest)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, deniedResponse.Body)
	_ = deniedResponse.Body.Close()
	if deniedResponse.StatusCode != http.StatusBadRequest || responsesCalls.Load() != 2 {
		t.Fatalf("disabled files status=%d provider calls=%d", deniedResponse.StatusCode, responsesCalls.Load())
	}
	streamContext, cancelStream := context.WithCancel(context.Background())
	streamRequest, err := http.NewRequestWithContext(streamContext, http.MethodPost, httpGateway.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"public-model","messages":[{"role":"user","content":"hello"}],"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	streamRequest.Header.Set("Content-Type", "application/json")
	streamRequest.Header.Set("X-Request-ID", "host-stream-cancel")
	streamResponse, err := http.DefaultClient.Do(streamRequest)
	if err != nil {
		t.Fatal(err)
	}
	if streamResponse.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(streamResponse.Body)
		_ = streamResponse.Body.Close()
		t.Fatalf("stream status = %d, body = %s", streamResponse.StatusCode, body)
	}
	select {
	case <-upstreamStarted:
	case <-time.After(5 * time.Second):
		cancelStream()
		body, _ := io.ReadAll(streamResponse.Body)
		t.Fatalf("provider stream did not start: %s", body)
	}
	firstDrainContext, cancelFirstDrain := context.WithTimeout(context.Background(), 10*time.Millisecond)
	if err := hostA.Drain(firstDrainContext); !errors.Is(err, context.DeadlineExceeded) {
		cancelFirstDrain()
		t.Fatalf("drain with active stream = %v", err)
	}
	cancelFirstDrain()
	cancelStream()
	_ = streamResponse.Body.Close()
	select {
	case <-upstreamCancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("provider stream context remained open after client cancellation")
	}

	terminalDeadline := time.Now().Add(5 * time.Second)
	for {
		queryContext, cancelQuery := context.WithTimeout(context.Background(), time.Second)
		queryTransaction, beginErr := database.BeginTxx(queryContext, nil)
		if beginErr != nil {
			cancelQuery()
			t.Fatalf("metering connection remained unavailable after stream cancellation: %v", beginErr)
		}
		usageRows, _, queryErr := cruds["api_usage"].GetRowsByWhereClauseWithTransaction(
			"api_usage", nil, queryTransaction, goqu.Ex{"request_id": "host-stream-cancel"},
		)
		_ = queryTransaction.Rollback()
		cancelQuery()
		if queryErr != nil {
			t.Fatal(queryErr)
		}
		if len(usageRows) == 1 && resource.StringOrEmpty(usageRows[0]["state"]) == "cancelled" &&
			resource.StringOrEmpty(usageRows[0]["response_body_encoding"]) == "utf8" {
			break
		}
		if time.Now().After(terminalDeadline) {
			t.Fatalf("stream cancellation did not terminalize generic usage: %#v", usageRows)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if inUse := database.Stats().InUse; inUse != 0 {
		t.Fatalf("database connections still in use after stream cancellation: %d", inUse)
	}
	var healthProbes atomic.Int64
	healthUpstream := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/v1/models" {
			http.NotFound(response, request)
			return
		}
		healthProbes.Add(1)
		response.Header().Set("Content-Type", "application/json")
		_, _ = response.Write([]byte(`{"object":"list","data":[]}`))
	}))
	defer healthUpstream.Close()
	healthRevision := hostB.Status().Revision
	update("llm_provider", "base_url", healthUpstream.URL+"/v1")
	update("llm_provider", "allow_insecure", true)
	update("llm_provider", "allow_private_network", true)
	update("llm_deployment", "health_check", `{"enabled":true,"interval_ms":1000,"timeout_ms":500,"failure_threshold":1}`)
	publishCatalogEvent(t, cruds["world"].PubSub, "llm_deployment")
	waitForGatewayStatus(t, hostB, func(status gateway.Status) bool { return status.Revision > healthRevision && status.Ready })
	healthDeadline := time.Now().Add(3 * time.Second)
	for healthProbes.Load() == 0 && time.Now().Before(healthDeadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if healthProbes.Load() == 0 {
		t.Fatal("Daptin gateway did not schedule the configured provider health check")
	}
	drainContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := hostA.Drain(drainContext); err != nil {
		t.Fatal(err)
	}
	if err := hostB.Drain(drainContext); err != nil {
		t.Fatal(err)
	}
}

func TestDaptinFilesRejectUnconfiguredDocumentStorageWithoutWriting(t *testing.T) {
	_, cruds, _, userReference := newCatalogTestResources(t)
	owner := &auth.SessionUser{UserId: 1, UserReferenceId: userReference, Groups: auth.GroupPermissionList{{
		GroupReferenceId: cruds["user_account"].AdministratorGroupId,
	}}}
	ctx := context.WithValue(context.Background(), "user", owner)
	store := daptinFiles{cruds: cruds}
	_, err := store.Create(ctx, contract.Principal{}, contract.CreateFileRequest{
		Filename: "requests.jsonl", ContentType: "application/jsonl", Purpose: contract.FilePurposeBatch,
		Data: []byte("{\"custom_id\":\"one\",\"method\":\"POST\",\"url\":\"/v1/chat/completions\",\"body\":{\"model\":\"public-model\",\"messages\":[{\"role\":\"user\",\"content\":\"hello\"}]}}\n"),
	})
	var public *contract.Error
	if !errors.As(err, &public) || public.Code != contract.ErrorUnavailable || public.HTTPStatus != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured document storage = %v", err)
	}
	transaction, err := cruds["document"].Connection().Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer transaction.Rollback()
	for _, tableName := range []string{"document", "llm_file"} {
		rows, _, readErr := cruds[tableName].GetRowsByWhereClauseWithTransaction(tableName, nil, transaction)
		if readErr != nil || len(rows) != 0 {
			t.Fatalf("%s partial rows = %d, %v", tableName, len(rows), readErr)
		}
	}
}

func TestBatchProcessorCanonicalQueriesReturnEmptyPages(t *testing.T) {
	database, cruds, _, userReference := newCatalogTestResources(t)
	owner := &auth.SessionUser{UserId: 1, UserReferenceId: userReference, Groups: auth.GroupPermissionList{{
		GroupReferenceId: cruds["user_account"].AdministratorGroupId,
	}}}
	ctx := context.WithValue(context.Background(), "user", owner)
	processor := &daptinBatchProcessor{cruds: cruds}
	transaction, err := database.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	candidates, err := processor.claimCandidates(ctx, time.Now().UTC(), transaction)
	_ = transaction.Rollback()
	if err != nil || len(candidates) != 0 {
		t.Fatalf("claim candidates = %#v, %v", candidates, err)
	}
	items, err := processor.pendingItems(ctx, contract.ID(daptinid.DaptinReferenceId(uuid.New()).String()))
	if err != nil || len(items) != 0 {
		t.Fatalf("pending items = %#v, %v", items, err)
	}
}

func newCatalogTestResources(t *testing.T) (*sqlx.DB, map[string]*resource.DbResource, *olric.EmbeddedClient, daptinid.DaptinReferenceId) {
	t.Helper()
	statementbuilder.InitialiseStatementBuilder("sqlite3")
	database, err := sqlx.Open("sqlite3", "file:llm-catalog-"+uuid.NewString()+"?mode=memory&cache=shared&_busy_timeout=10000")
	if err != nil {
		t.Fatal(err)
	}
	database.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = database.Close() })

	tables := make([]table_info.TableInfo, 0, len(resource.StandardTables))
	for _, table := range resource.StandardTables {
		copyOfTable := table
		copyOfTable.Columns = append([]api2go.ColumnInfo(nil), table.Columns...)
		copyOfTable.Relations = append([]api2go.TableRelation(nil), table.Relations...)
		tables = append(tables, copyOfTable)
	}
	config := resource.CmsConfig{Tables: tables}
	resource.CheckRelations(&config)
	required := map[string]bool{
		"world": true, "usergroup": true, "user_account": true, "credential": true, "document": true,
		"llm_provider": true, "llm_model": true, "llm_deployment": true,
		"llm_file": true, "llm_batch": true, "llm_batch_item": true,
		"api_plan": true, "api_member": true, "api_usage": true, "api_quota": true,
		"api_usage_api_usage_id_has_usergroup_usergroup_id":           true,
		"llm_model_llm_model_id_has_usergroup_usergroup_id":           true,
		"user_account_user_account_id_has_usergroup_usergroup_id":     true,
		"credential_credential_id_has_usergroup_usergroup_id":         true,
		"llm_provider_llm_provider_id_has_usergroup_usergroup_id":     true,
		"llm_deployment_llm_deployment_id_has_usergroup_usergroup_id": true,
		"document_document_id_has_usergroup_usergroup_id":             true,
		"llm_file_llm_file_id_has_usergroup_usergroup_id":             true,
		"llm_batch_llm_batch_id_has_usergroup_usergroup_id":           true,
		"llm_batch_item_llm_batch_item_id_has_usergroup_usergroup_id": true,
	}
	selected := make([]table_info.TableInfo, 0, len(required))
	for _, table := range config.Tables {
		if required[table.TableName] {
			selected = append(selected, table)
		}
	}
	config.Tables = selected
	resource.CheckAllTableStatus(&config, database)
	resource.CreateRelations(&config, database)
	constraintTransaction, err := database.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	resource.CreateUniqueConstraints(&config, constraintTransaction)
	if err := constraintTransaction.Commit(); err != nil {
		t.Fatal(err)
	}
	resource.CreateIndexes(&config, database)

	bootstrapTransaction, err := database.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	if err := resource.UpdateWorldTable(&config, bootstrapTransaction); err != nil {
		_ = bootstrapTransaction.Rollback()
		t.Fatalf("bootstrap canonical Daptin data: %v", err)
	}
	if err := bootstrapTransaction.Commit(); err != nil {
		t.Fatal(err)
	}
	referenceTransaction, err := database.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	userReference, err := resource.GetIdToReferenceIdWithTransaction("user_account", 1, referenceTransaction)
	if err != nil {
		_ = referenceTransaction.Rollback()
		t.Fatalf("resolve canonical bootstrap user: %v", err)
	}
	if err := referenceTransaction.Commit(); err != nil {
		t.Fatal(err)
	}

	configStore, err := resource.NewConfigStore(database)
	if err != nil {
		t.Fatal(err)
	}
	configTransaction, err := database.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	if err := configStore.SetConfigValueFor("encryption.secret", "0123456789abcdef0123456789abcdef", "backend", configTransaction); err != nil {
		_ = configTransaction.Rollback()
		t.Fatal(err)
	}
	if err := configTransaction.Commit(); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	started := make(chan struct{})
	olricConfiguration := olricconfig.New("local")
	olricConfiguration.BindAddr = "127.0.0.1"
	olricConfiguration.BindPort = port
	olricConfiguration.MemberlistConfig.BindAddr = "127.0.0.1"
	olricConfiguration.MemberlistConfig.BindPort = 0
	olricConfiguration.MemberlistConfig.Name = net.JoinHostPort(olricConfiguration.BindAddr, strconv.Itoa(port))
	olricConfiguration.LogOutput = nil
	olricConfiguration.Started = func() { close(started) }
	embedded, err := olric.New(olricConfiguration)
	if err != nil {
		t.Fatal(err)
	}
	olricErrors := make(chan error, 1)
	go func() { olricErrors <- embedded.Start() }()
	select {
	case <-started:
	case err := <-olricErrors:
		t.Fatalf("start Olric: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Olric startup")
	}
	t.Cleanup(func() {
		shutdownContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = embedded.Shutdown(shutdownContext)
		select {
		case <-olricErrors:
		case <-time.After(5 * time.Second):
			t.Error("timed out waiting for Olric shutdown")
		}
	})
	client := embedded.NewEmbeddedClient()
	pubsub, err := client.NewPubSub(olric.ToAddress(net.JoinHostPort(olricConfiguration.BindAddr, strconv.Itoa(port))))
	if err != nil {
		t.Fatalf("create catalog pubsub: %v", err)
	}

	previousCache := resource.OlricCache
	resource.OlricCache = nil
	t.Cleanup(func() { resource.OlricCache = previousCache })
	cruds := make(map[string]*resource.DbResource, len(config.Tables))
	previousCruds := make(map[string]*resource.DbResource, len(config.Tables))
	for _, table := range config.Tables {
		previousCruds[table.TableName] = resource.CRUD_MAP[table.TableName]
		model := api2go.NewApi2GoModel(table.TableName, table.Columns, int64(table.DefaultPermission), table.Relations)
		crud, createErr := resource.NewDbResource(model, database, &resource.MiddlewareSet{}, cruds, configStore, client, table)
		if createErr != nil {
			t.Fatalf("create %s resource: %v", table.TableName, createErr)
		}
		cruds[table.TableName] = crud
	}
	for _, crud := range cruds {
		crud.PubSub = pubsub
	}
	t.Cleanup(func() {
		for tableName, previous := range previousCruds {
			if previous == nil {
				delete(resource.CRUD_MAP, tableName)
			} else {
				resource.CRUD_MAP[tableName] = previous
			}
		}
	})
	return database, cruds, client, userReference
}

func newCatalogClusterClient(t *testing.T, embedded *olric.EmbeddedClient) *olric.ClusterClient {
	t.Helper()
	members, err := embedded.Members(context.Background())
	if err != nil || len(members) != 1 {
		t.Fatalf("resolve local Olric member: members=%v err=%v", members, err)
	}
	client, err := olric.NewClusterClient([]string{members[0].Name})
	if err != nil {
		t.Fatalf("connect to local Olric member: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := client.Close(ctx); err != nil {
			t.Errorf("close Olric cluster client: %v", err)
		}
	})
	return client
}

func waitForCatalogSubscribers(t *testing.T, pubsub *olric.PubSub, expected int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		subscribers, err := pubsub.PubSubNumSub(context.Background(), "credential", "llm_provider", "llm_model", "llm_deployment")
		if err == nil && subscribers["credential"] >= expected && subscribers["llm_provider"] >= expected && subscribers["llm_model"] >= expected && subscribers["llm_deployment"] >= expected {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d LLM catalog subscribers", expected)
}

func publishCatalogEvent(t *testing.T, pubsub *olric.PubSub, tableName string) {
	t.Helper()
	if _, err := pubsub.Publish(context.Background(), tableName, resource.WsOutMessage{
		Type: "event", Topic: tableName, Event: "update", Source: "database",
	}); err != nil {
		t.Fatalf("publish %s catalog event: %v", tableName, err)
	}
}

func waitForGatewayStatus(t *testing.T, host *Gateway, matches func(gateway.Status) bool) gateway.Status {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		status := host.Status()
		if matches(status) {
			return status
		}
		time.Sleep(10 * time.Millisecond)
	}
	status := host.Status()
	t.Fatalf("timed out waiting for gateway status; last status: %#v", status)
	return status
}

func newTestCatalog(t testing.TB, cruds map[string]*resource.DbResource) *daptinCatalog {
	t.Helper()
	registry, err := newGuardrailRegistry()
	if err != nil {
		t.Fatal(err)
	}
	return &daptinCatalog{cruds: cruds, guardrails: registry}
}
