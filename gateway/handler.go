// Package gateway exposes one owner-local node to authenticated Bucket clients.
// It has no account database, billing policy or access to daemon control routes.
package gateway

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/dewebprotocol/malt-client/node"
	"github.com/dewebprotocol/malt-client/node/history"
	"github.com/dewebprotocol/malt-client/node/httpapi"
	maltprofile "github.com/dewebprotocol/malt-client/node/profile"
	"github.com/dewebprotocol/malt-client/nodeapi"
	"github.com/dewebprotocol/malt-client/storage"
)

type handler struct{ n *node.Node }

// NewHandler grants the token holder owner access to this one Bucket. Keep
// the handler on a private listener or behind an authenticated TLS endpoint.
func NewHandler(n *node.Node, token string) (http.Handler, error) {
	if n == nil || n.History == nil || n.CAS == nil || n.Native == nil {
		return nil, errors.New("an initialized node is required")
	}
	if err := validateToken(token); err != nil {
		return nil, err
	}
	h := handler{n}
	mux := http.NewServeMux()
	base := "/v1/buckets/" + n.BucketID()
	bucket := map[string]string{"id": n.BucketID(), "name": n.BucketID(), "tenant_id": "self", "role": "owner", "state": "active", "created_by": "self", "layout": n.Layout()}
	if n.Encryption() != "" {
		bucket["encryption"] = n.Encryption()
	}
	mux.HandleFunc("GET /v1/me", func(w http.ResponseWriter, r *http.Request) {
		write(w, 200, map[string]string{"tenant_id": "self", "principal_id": "self", "credential_id": "local"})
	})
	mux.HandleFunc("GET /v1/buckets", func(w http.ResponseWriter, r *http.Request) { write(w, 200, map[string]any{"buckets": []any{bucket}}) })
	mux.HandleFunc("GET "+base, func(w http.ResponseWriter, r *http.Request) { write(w, 200, bucket) })
	mux.HandleFunc("GET "+base+"/signing-info", func(w http.ResponseWriter, r *http.Request) { write(w, 200, n.History.SigningInfo()) })
	mux.HandleFunc("GET "+base+"/head", func(w http.ResponseWriter, r *http.Request) {
		ref, err := n.History.Head(r.Context(), r.URL.Query().Get("branch"))
		respond(w, 200, ref, err)
	})
	mux.HandleFunc("GET "+base+"/head/events", h.headEvents)
	mux.HandleFunc("GET "+base+"/commits/{id}", func(w http.ResponseWriter, r *http.Request) {
		commit, err := n.History.GetCommit(r.Context(), r.PathValue("id"))
		respond(w, 200, commit, err)
	})
	mux.HandleFunc("GET "+base+"/branches", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			reject(w, http.StatusBadRequest)
			return
		}
		var since uint64
		if values, ok := query["since"]; ok {
			since, err = strconv.ParseUint(query.Get("since"), 10, 64)
			if len(values) != 1 || err != nil || since == 0 {
				reject(w, http.StatusBadRequest)
				return
			}
		}
		snapshot, err := n.History.FetchRefs(r.Context(), since)
		respond(w, http.StatusOK, snapshot, err)
	})
	mux.HandleFunc("POST "+base+"/branches", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Name string `json:"name"`
			From string `json:"from_commit"`
		}
		if !decode(w, r, 1<<16, &request) {
			return
		}
		ref, err := n.History.CreateBranch(r.Context(), request.Name, request.From)
		respond(w, 201, ref, err)
	})
	mux.HandleFunc("POST "+base+"/push", func(w http.ResponseWriter, r *http.Request) {
		var request nodeapi.ApplyRequest
		if !decode(w, r, 1<<20, &request) {
			return
		}
		result, err := n.History.Push(r.Context(), request)
		if err == nil {
			// Do not enlarge a durable receipt or turn a failed observation
			// into a failed publication. Large sets use a separate fetch.
			const maxSnapshot = 1 << 20
			if refs, readErr := n.History.PushRefs(r.Context(), maxSnapshot); readErr == nil {
				if data, encodeErr := json.Marshal(refs); encodeErr == nil && len(data) <= maxSnapshot {
					result.BucketHead = refs
				}
			}
		}
		status := http.StatusCreated
		if result.Status == "branched" {
			status = http.StatusConflict
		}
		respond(w, status, result, err)
	})
	mux.HandleFunc("POST "+base+"/cas", h.put)
	mux.HandleFunc("POST "+base+"/cas/batch", h.batch)
	mux.HandleFunc("POST "+base+"/cas/has", h.has)
	mux.HandleFunc("GET "+base+"/cas/{cid}", h.get)
	mux.HandleFunc("POST "+base+"/authentication/query", h.query)
	updates := httpapi.Updates{Planner: n.Native, Failure: failure}
	mux.HandleFunc("GET "+base+"/authentication/updates/{root}", func(w http.ResponseWriter, r *http.Request) { updates.BucketBase(w, r, n.Native) })
	mux.HandleFunc("POST "+base+"/authentication/updates", func(w http.ResponseWriter, r *http.Request) { updates.Submit(w, r, n, nil) })
	mux.HandleFunc("POST "+base+"/authentication/update-batches", func(w http.ResponseWriter, r *http.Request) { updates.Submit(w, r, nil, n.Authentication) })
	expected := sha256.Sum256([]byte("Bearer " + token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if r.URL.Path == "/healthz" && r.Method == http.MethodGet {
			write(w, 200, map[string]string{"status": "ok", "arctable_mode": "versioned", "default_commitment_backend": "kzg", "commitment_backends": "kzg,ipa"})
			return
		}
		incoming := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		if len(r.Header.Values("Authorization")) != 1 || subtle.ConstantTimeCompare(incoming[:], expected[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			reject(w, http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	}), nil
}

func validateToken(token string) error {
	if len(token) < 32 || len(token) > 4096 || strings.IndexFunc(token, func(r rune) bool { return r <= 32 || r >= 127 }) >= 0 {
		return errors.New("use a private bearer token of 32 to 4096 printable non-space ASCII characters")
	}
	return nil
}

func write(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func reject(w http.ResponseWriter, status int) {
	write(w, status, map[string]string{"code": http.StatusText(status), "message": http.StatusText(status)})
}

func respond(w http.ResponseWriter, status int, value any, err error) {
	if err != nil {
		failure(w, err)
		return
	}
	write(w, status, value)
}

func failure(w http.ResponseWriter, err error) {
	var svc *backend.ServiceError
	var large *http.MaxBytesError
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, history.ErrNotFound), errors.Is(err, nodeapi.ErrNotFound), errors.Is(err, maltprofile.ErrRootNotMaterialized):
		status = http.StatusNotFound
	case errors.Is(err, history.ErrConflict):
		status = http.StatusConflict
	case errors.Is(err, history.ErrInvalid):
		status = http.StatusBadRequest
	case errors.As(err, &large), errors.Is(err, backend.ErrBlobTooLarge):
		status = http.StatusRequestEntityTooLarge
	case errors.As(err, &svc):
		switch svc.Code {
		case backend.ErrorConflict:
			status = http.StatusConflict
		case backend.ErrorInvalidArgument, backend.ErrorMalformedData:
			status = http.StatusBadRequest
		case backend.ErrorNotFound:
			status = http.StatusNotFound
		case backend.ErrorResourceLimit:
			status = http.StatusRequestEntityTooLarge
		case backend.ErrorUnavailable:
			status = http.StatusServiceUnavailable
		case backend.ErrorOutOfRange:
			status = http.StatusRequestedRangeNotSatisfiable
		case backend.ErrorGone:
			status = http.StatusGone
		}
	}
	reject(w, status)
}

func decode(w http.ResponseWriter, r *http.Request, max int64, v any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, max))
	d.DisallowUnknownFields()
	err := d.Decode(v)
	if err == nil {
		err = d.Decode(new(any))
		if err == io.EOF {
			return true
		}
	}
	var large *http.MaxBytesError
	if errors.As(err, &large) {
		reject(w, http.StatusRequestEntityTooLarge)
	} else {
		reject(w, http.StatusBadRequest)
	}
	return false
}
