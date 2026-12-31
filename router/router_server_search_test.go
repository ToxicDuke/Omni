package router

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/remote"
	"github.com/pterodactyl/wings/server"
)

func TestFileSearchRoute(t *testing.T) {
	old := config.Get()
	t.Cleanup(func() { config.Set(old) })
	cfg := config.Get()
	cfg.AuthenticationToken = "search-test"
	cfg.Token.Token = cfg.AuthenticationToken
	cfg.System.Data = t.TempDir()
	config.Set(cfg)
	client := backupTestRemoteClient{}
	manager := server.NewEmptyManager(client)
	s, err := manager.InitServer(remote.ServerConfigurationResponse{
		Settings: []byte(`{"uuid":"search"}`), ProcessConfiguration: &remote.ProcessConfiguration{},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.CleanupForDestroy)
	manager.Add(s)
	if err := os.Mkdir(filepath.Join(s.Filesystem().Path(), "cfg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Filesystem().Path(), "cfg", "server.cfg"), []byte("hostname test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := Configure(manager, client)
	const valid = `{"directory":"/","query":"server","cursor":null}`
	for _, tc := range []struct {
		token, body string
		want        int
	}{
		{"", valid, http.StatusUnauthorized},
		{"invalid", valid, http.StatusForbidden},
		{"search-test", `{`, http.StatusBadRequest},
		{"search-test", `{"directory":"/","query":"ab"}`, http.StatusBadRequest},
		{"search-test", `{"directory":"/gone","query":"server"}`, http.StatusNotFound},
		{"search-test", `{"directory":"/","query":"server","cursor":"expired"}`, http.StatusConflict},
		{"search-test", valid, http.StatusOK},
	} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/servers/search/files/search", strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		r.ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Fatalf("got %d for %s, expected %d: %s", w.Code, tc.body, tc.want, w.Body)
		}
		if w.Code != http.StatusOK {
			if !strings.Contains(w.Body.String(), `"error"`) {
				t.Fatalf("missing JSON error: %s", w.Body)
			}
			continue
		}
		var page struct {
			Files      []map[string]any `json:"files"`
			Cursor     json.RawMessage  `json:"cursor"`
			Incomplete *bool            `json:"incomplete"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		if len(page.Files) != 1 || string(page.Cursor) != "null" || page.Incomplete == nil || *page.Incomplete {
			t.Fatalf("invalid search page: %s", w.Body)
		}
		f := page.Files[0]
		if f["name"] != "server.cfg" || f["parent"] != "/cfg" || f["file"] != true || f["symlink"] != false ||
			!strings.HasPrefix(f["mime"].(string), "text/plain") || f["mode_bits"] != "644" || f["modified"] == nil || f["created"] == nil {
			t.Fatalf("invalid metadata: %v", f)
		}
	}
}
