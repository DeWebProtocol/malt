package gateway

import (
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/dewebprotocol/malt-client/node/httpapi"
	"github.com/dewebprotocol/malt-client/nodeapi"
	"github.com/dewebprotocol/malt-core/protocol"
	cid "github.com/ipfs/go-cid"
)

const (
	maxBlocks = 4096
	maxBytes  = 64 << 20
)

func (h handler) put(w http.ResponseWriter, r *http.Request) {
	codec := uint64(cid.Raw)
	if text := r.URL.Query().Get("codec"); text != "" {
		x, err := strconv.ParseUint(text, 10, 64)
		if err != nil {
			reject(w, 400)
			return
		}
		codec = x
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBytes))
	if err != nil {
		var large *http.MaxBytesError
		if errors.As(err, &large) {
			reject(w, 413)
		} else {
			reject(w, 400)
		}
		return
	}
	key, err := h.n.CAS.PutWithCodec(r.Context(), body, codec)
	respond(w, 201, map[string]string{"cid": key.String()}, err)
}

func (h handler) get(w http.ResponseWriter, r *http.Request) {
	key, err := cid.Parse(r.PathValue("cid"))
	if err != nil {
		reject(w, 400)
		return
	}
	if r.Method == http.MethodHead {
		exists, err := h.n.CAS.Has(r.Context(), key)
		if err != nil {
			failure(w, err)
			return
		}
		if !exists {
			reject(w, 404)
			return
		}
		w.WriteHeader(200)
		return
	}
	b, err := h.n.CAS.Get(r.Context(), key)
	if err != nil {
		failure(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(200)
	_, _ = w.Write(b)
}

func (h handler) batch(w http.ResponseWriter, r *http.Request) {
	var request httpapi.CASPutBatchRequest
	if !decode(w, r, 96<<20, &request) {
		return
	}
	if request.Profile != httpapi.CASPutBatchProfile || len(request.Blocks) == 0 || len(request.Blocks) > maxBlocks {
		reject(w, 400)
		return
	}
	blocks := make([]nodeapi.Block, len(request.Blocks))
	remaining := maxBytes
	for i, b := range request.Blocks {
		remaining -= len(b.Data)
		if remaining < 0 {
			reject(w, 413)
			return
		}
		blocks[i] = nodeapi.Block{Codec: b.Codec, Data: b.Data}
	}
	result, err := h.n.CAS.PutBatch(r.Context(), blocks)
	if err != nil {
		failure(w, err)
		return
	}
	answer := httpapi.CASPutBatchResponse{Profile: request.Profile, Results: make([]httpapi.CASPutBatchResult, len(result))}
	for i, b := range result {
		answer.Results[i] = httpapi.CASPutBatchResult{CID: b.CID.String(), Status: string(b.Status)}
	}
	write(w, 201, answer)
}

func (h handler) has(w http.ResponseWriter, r *http.Request) {
	var req httpapi.CASHasBatchRequest
	if !decode(w, r, 2<<20, &req) {
		return
	}
	if req.Profile != httpapi.CASHasBatchProfile || len(req.CIDs) == 0 || len(req.CIDs) > maxBlocks {
		reject(w, 400)
		return
	}
	keys := make([]cid.Cid, len(req.CIDs))
	for i, s := range req.CIDs {
		k, err := cid.Parse(s)
		if err != nil {
			reject(w, 400)
			return
		}
		keys[i] = k
	}
	present, err := h.n.CAS.HasBatch(r.Context(), keys)
	if err != nil {
		failure(w, err)
		return
	}
	answer := httpapi.CASHasBatchResponse{Profile: req.Profile, Results: make([]httpapi.CASHasBatchResult, len(present))}
	for i, v := range present {
		answer.Results[i] = httpapi.CASHasBatchResult{CID: keys[i].String(), Present: v}
	}
	write(w, 200, answer)
}

func (h handler) query(w http.ResponseWriter, r *http.Request) {
	raw, ok := httpapi.AuthenticationBody(w, r)
	if !ok {
		return
	}
	q, err := protocol.DecodeAuthenticationRequest(raw)
	if err != nil {
		reject(w, 400)
		return
	}
	result, err := h.n.Authenticate(r.Context(), q)
	if err != nil {
		failure(w, err)
		return
	}
	httpapi.SetAuthenticationHeaders(w.Header())
	w.Header().Set("Vary", "Accept")
	if r.Header.Get("Accept") == protocol.ProofListMediaType {
		data, err := protocol.EncodeProofList(q, *result)
		if err != nil {
			failure(w, err)
			return
		}
		w.Header().Set("Content-Type", protocol.ProofListMediaType)
		w.WriteHeader(200)
		_, _ = w.Write(data)
		return
	}
	write(w, 200, result)
}
