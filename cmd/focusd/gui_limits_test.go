package main

import (
	"net/http"
	"strings"
	"testing"
)

// Hostile requests are rejected and the server keeps answering.
func TestAPIResourceLimits(t *testing.T) {
	srv := newTestAPI(t)

	body := `{"sql":"SELECT '` + strings.Repeat("a", maxRequestBody) + `'"}`
	for _, path := range []string{"/api/query", "/api/script", "/api/validate"} {
		res, err := http.Post(srv.URL+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusRequestEntityTooLarge {
			t.Errorf("%s: status %d, want 413", path, res.StatusCode)
		}
	}

	const n = 100000
	for _, sql := range []string{
		"SELECT " + strings.Repeat("(", n) + "1" + strings.Repeat(")", n),
		"SELECT " + strings.Repeat("- ", n) + "1",
		"SELECT 1" + strings.Repeat("+1", n),
	} {
		for _, path := range []string{"/api/query", "/api/script", "/api/validate"} {
			out := postQuery(t, srv, path, map[string]interface{}{"sql": sql})
			if e, _ := out["error"].(string); !strings.Contains(e, "too deeply nested") {
				t.Errorf("%s %.20s: %v", path, sql, out["error"])
			}
		}
	}

	mustOK(t, srv, "SELECT 1 + 1 AS s", "")
}
