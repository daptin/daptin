package server

import (
	stdjson "encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/artpar/api2go/v2"
	"github.com/artpar/api2go/v2/jsonapi"
	"github.com/artpar/api2go/v2/routing"
	"github.com/daptin/daptin/server/resource"
)

type relationshipRouter struct {
	routing.Routeable
	resources map[string]*resource.DbResource
}

func (router relationshipRouter) Handle(method, path string, fallback routing.HandlerFunc) {
	// api2go registers routes from schema metadata. Keep its record and
	// paginated linkage handlers, and supply the linkage operations whose
	// semantics require Daptin's transactional resource lifecycle.
	parts := strings.Split(path, "/")
	if len(parts) == 6 && parts[1] == "api" && parts[3] == ":id" && parts[4] == "relationships" {
		if crud := router.resources[parts[2]]; crud != nil {
			for _, relation := range crud.RelationshipReferences() {
				if relation.Name != parts[5] {
					continue
				}
				many := relation.Relationship == jsonapi.ToManyRelationship
				switch method {
				case http.MethodGet:
					if !many {
						fallback = relationshipHandler(crud, relation)
					}
				case http.MethodPatch:
					fallback = relationshipHandler(crud, relation)
					if relation.Name != jsonapi.Pluralize(relation.Name) {
						for _, verb := range []string{http.MethodPost, http.MethodDelete} {
							router.Routeable.Handle(verb, path, fallback)
						}
					}
				case http.MethodPost, http.MethodDelete:
					fallback = relationshipHandler(crud, relation)
				}
				break
			}
		}
	}
	router.Routeable.Handle(method, path, fallback)
}

func relationshipHandler(crud *resource.DbResource, relation jsonapi.Reference) routing.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request, params map[string]string) {
		req := api2go.Request{PlainRequest: r, QueryParams: r.URL.Query(), Header: r.Header}
		var err error
		if r.Method == http.MethodGet {
			var response api2go.Responder
			_, response, err = crud.FindRelationship(params["id"], relation, req)
			if err == nil {
				w.Header().Set("Content-Type", "application/vnd.api+json")
				_ = stdjson.NewEncoder(w).Encode(response.Result())
				return
			}
		} else if relation.Relationship == jsonapi.ToOneRelationship && r.Method != http.MethodPatch {
			err = api2go.NewHTTPError(nil, "use PATCH on a to-one relationship", http.StatusMethodNotAllowed)
		} else {
			var document struct {
				Data stdjson.RawMessage `json:"data"`
			}
			decoder := stdjson.NewDecoder(r.Body)
			if decodeErr := decoder.Decode(&document); decodeErr != nil || decoder.Decode(new(stdjson.RawMessage)) != io.EOF {
				err = api2go.NewHTTPError(nil, "invalid relationship document", http.StatusBadRequest)
			} else {
				err = crud.MutateRelationship(params["id"], relation, document.Data, req)
			}
			if err == nil {
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		status := http.StatusInternalServerError
		title := http.StatusText(status)
		var httpError api2go.HTTPError
		if errors.As(err, &httpError) {
			status, title = httpError.Status(), httpError.Error()
		} else if errors.Is(err, resource.ErrVersionConflict) {
			status, title = http.StatusConflict, "resource version conflict"
		}
		if status == http.StatusMethodNotAllowed {
			w.Header().Set("Allow", "GET, PATCH")
		}
		w.Header().Set("Content-Type", "application/vnd.api+json")
		w.WriteHeader(status)
		_ = stdjson.NewEncoder(w).Encode(map[string]interface{}{
			"errors": []map[string]string{{"status": strconv.Itoa(status), "title": title}},
		})
	}
}
