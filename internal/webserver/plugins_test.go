package webserver

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
)

func servePlugins(t *testing.T, dir string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	ws := &WebServer{PluginsDir: dir}
	router.GET("/plugins.js", ws.httpPlugins)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/plugins.js", nil))
	return rec
}

func TestHTTPPluginsConcatenatesMatchingBundles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	files := map[string]string{
		"plugin-a.js":                              "a()",
		"resources/b/extension-plugin-b.js":        "b()",
		"resources/promoter/extension-promoter.js": "promoter()",
		"notes.txt":                                "text",
		"resources/b/plugin-b.js.map":              "map",
	}
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	rec := servePlugins(t, dir)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/javascript" {
		t.Errorf("Content-Type = %q", got)
	}
	want := wrappedPlugin("plugin-a.js", "a()") + wrappedPlugin("resources/b/extension-plugin-b.js", "b()")
	if got := rec.Body.String(); got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
}

func wrappedPlugin(name, content string) string {
	return "try {\n" + content + "\n} catch (e) {\nconsole.error('Plugin file ' + \"" + name + "\" + ' failed to load', e);\n}\n"
}

func TestHTTPPluginsIsolatesEachFileInTryCatch(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	files := map[string]string{
		"plugin-a.js":         "throw new Error('boom')",
		"plugin-b.js":         "b() // trailing comment",
		"plugin-\"quote\".js": "c()",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	rec := servePlugins(t, dir)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	want := "try {\nc()\n} catch (e) {\nconsole.error('Plugin file ' + \"plugin-\\\"quote\\\".js\" + ' failed to load', e);\n}\n" +
		wrappedPlugin("plugin-a.js", "throw new Error('boom')") +
		wrappedPlugin("plugin-b.js", "b() // trailing comment")
	if got := rec.Body.String(); got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
}

func TestHTTPPluginsServesEmptyScriptWhenDirMissing(t *testing.T) {
	t.Parallel()
	rec := servePlugins(t, filepath.Join(t.TempDir(), "missing"))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("body = %q, want empty", rec.Body.String())
	}
}
