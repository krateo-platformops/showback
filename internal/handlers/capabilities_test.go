package handlers

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
)

// GET /v1/capabilities is public (no token) and says this showback takes the piece fields and the lease epoch (piece_epoch) of a usage record, and the tags of a ledger revision (resourceTags).
func TestCapabilitiesAnnouncePieces(t *testing.T) {
	mux := http.NewServeMux()
	Routes(mux, &fakeBackend{}, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/capabilities", nil))
	var got map[string]bool
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &got) != nil || !got["usagePieces"] || !got["usagePieceEpoch"] || !got["resourceTags"] {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
}
