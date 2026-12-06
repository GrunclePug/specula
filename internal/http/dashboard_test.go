package http

import (
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/grunclepug/specula/internal/db"
	"github.com/grunclepug/specula/internal/provider"
)

func TestDashboardStatusRefresh(t *testing.T) {
	ctx := t.Context()
	database, err := db.New(ctx, filepath.Join(t.TempDir(), "specula.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	const group = "Edge & Web"
	if err := database.AddHost(ctx, "edge.example", "Edge", []string{group}); err != nil {
		t.Fatal(err)
	}
	if err := database.AddHost(ctx, "other.example", "Other", nil); err != nil {
		t.Fatal(err)
	}
	handler, err := NewHandler(database, provider.NewJSONAPIProvider(database), "test")
	if err != nil {
		t.Fatal(err)
	}
	router := NewRouter(handler)
	get := func(path string) string {
		t.Helper()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s returned %d: %s", path, w.Code, w.Body.String())
		}
		return w.Body.String()
	}

	query := "?group=" + url.QueryEscape(group) + "&sort=name"
	page := get("/" + query)
	if !strings.Contains(html.UnescapeString(page), `hx-get="/status-table`+query+`"`) {
		t.Fatal("status refresh URL does not preserve the group filter and sort order")
	}
	update := get("/status-table" + query)
	const rowID = `id="status-host-656467652e6578616d706c65"`
	if !strings.Contains(page, rowID) || !strings.Contains(update, rowID) || strings.Contains(update, "other.example") {
		t.Fatal("dashboard and refresh must render the same stable ID for the filtered row")
	}

	if err := database.DeleteHost(ctx, "edge.example"); err != nil {
		t.Fatal(err)
	}
	if empty := get("/status-table" + query); !strings.Contains(empty, `id="status-empty"`) || strings.Contains(empty, rowID) {
		t.Fatal("refresh must replace the last deleted row with the empty state")
	}
}
