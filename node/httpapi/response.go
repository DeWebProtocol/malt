package httpapi

import (
	"encoding/json"
	"errors"
	"github.com/dewebprotocol/malt-core/protocol"
	"io"
	"net/http"
)

func AuthenticationBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, protocol.MaxVerificationJSONBytes)
	data, err := io.ReadAll(r.Body)
	if err != nil {
		var large *http.MaxBytesError
		if errors.As(err, &large) {
			writeError(w, http.StatusRequestEntityTooLarge, "authentication body exceeds protocol limit")
		} else {
			writeError(w, http.StatusBadRequest, err.Error())
		}
		return nil, false
	}
	return data, true
}
func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{"code": http.StatusText(status), "message": message})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func SetAuthenticationHeaders(header http.Header) {
	header.Set(AuthenticationPublicationHeader, "separate")
	header.Set(AuthenticationTrustHeader, "client-owned")
}
