package speedtest

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
)

// NewHandler serves POST /speedtest: the body is a Request, the response a
// Result. Tests run one at a time so two downloads never share the link;
// a concurrent request gets 409.
func NewHandler(d Dialers) http.Handler {
	var mu sync.Mutex
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeErr(w, http.StatusMethodNotAllowed, "use POST with a JSON body")
			return
		}
		var req Request
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, "decode request: "+err.Error())
			return
		}
		if _, _, _, err := parseRequest(req); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if !mu.TryLock() {
			writeErr(w, http.StatusConflict, "another speedtest is running; retry when it finishes")
			return
		}
		defer mu.Unlock()

		ctx, cancel := context.WithTimeout(r.Context(), Budget(req))
		defer cancel()
		res, err := Run(ctx, req, d)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(res)
	})
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
