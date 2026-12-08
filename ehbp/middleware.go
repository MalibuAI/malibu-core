package ehbp

import (
	"encoding/json"
	"net/http"
)

type problemDetails struct {
	Type  string `json:"type"`
	Title string `json:"title"`
}

// WriteProblemKeyConfig writes an RFC 9457 / EHBP SPEC 5.4.2 422 problem response
// signaling clients to refresh /.well-known/hpke-keys and retry once.
func WriteProblemKeyConfig(w http.ResponseWriter, title string) {
	if title == "" {
		title = "key configuration mismatch"
	}
	w.Header().Set("Content-Type", ProblemJSONMediaType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusUnprocessableEntity)
	_ = json.NewEncoder(w).Encode(problemDetails{
		Type:  KeyConfigProblemType,
		Title: title,
	})
}

func sendMiddlewareError(w http.ResponseWriter, text string, status int) {
	if status == http.StatusUnprocessableEntity {
		WriteProblemKeyConfig(w, text)
		return
	}
	http.Error(w, text, status)
}

func statusForProtocolError(err error) int {
	if IsKeyConfigError(err) {
		return http.StatusUnprocessableEntity
	}
	if IsClientError(err) {
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

// Middleware decrypts EHBP request bodies and encrypts responses using the receiver Identity.
// Bodyless requests without Ehbp-Encapsulated-Key pass through unencrypted.
func (i *Identity) Middleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if len(r.Header.Values(EncapsulatedKeyHeader)) == 0 {
				next.ServeHTTP(w, r)
				return
			}

			respCtx, err := i.DecryptRequestWithContext(r)
			if err != nil {
				sendMiddlewareError(w, "failed to decrypt request", statusForProtocolError(err))
				return
			}

			if err := respCtx.decryptor.requireRequestPayload(); err != nil {
				sendMiddlewareError(w, "failed to read decrypted request body", statusForProtocolError(err))
				_ = r.Body.Close()
				return
			}

			encryptedWriter, err := i.SetupDerivedResponseEncryption(w, respCtx)
			if err != nil {
				sendMiddlewareError(w, "failed to setup response encryption", statusForProtocolError(err))
				return
			}

			next.ServeHTTP(encryptedWriter, r)

			if ferr := respCtx.decryptor.Err(); ferr != nil {
				if !encryptedWriter.wroteHeader {
					w.Header().Del(ResponseNonceHeader)
					w.Header().Del("Transfer-Encoding")
					sendMiddlewareError(w, "failed to read decrypted request body", statusForProtocolError(ferr))
					return
				}
				panic(http.ErrAbortHandler)
			}
			if err := encryptedWriter.Finish(); err != nil {
				panic(http.ErrAbortHandler)
			}
		})
	}
}
