package adapters

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

func TestDeepSeekFilesClient_CRUDAndValidation(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/files":
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Fatal(err)
			}
			if r.FormValue("expires_after[seconds]") != "7200" {
				t.Fatalf("unexpected expires_after: %s", r.FormValue("expires_after[seconds]"))
			}
			_ = json.NewEncoder(w).Encode(DeepSeekFileObject{
				ID:        "file-123",
				Filename:  "shot.png",
				MIMEType:  "image/png",
				SizeBytes: 4,
				CreatedAt: 1000,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/files":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data":     []DeepSeekFileObject{{ID: "file-123"}},
				"first_id": "file-123",
				"last_id":  "file-123",
				"has_more": false,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/files/file-123":
			_ = json.NewEncoder(w).Encode(DeepSeekFileObject{ID: "file-123", Filename: "shot.png"})
		case r.Method == http.MethodDelete && r.URL.Path == "/files/file-123":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "file-123", "type": "file_deleted"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewDeepSeekFilesClient(srv.URL, "sk-test")
	client.HTTPClient = srv.Client()

	if _, err := client.Upload(t.Context(), []byte("data"), "image/png", "shot.png", 60); err == nil {
		t.Fatal("expected expiry < 3600 validation error")
	}

	uploaded, err := client.Upload(t.Context(), []byte("PNG!"), "image/png", "shot.png", 7200)
	if err != nil || uploaded.ID != "file-123" || uploaded.ExpiresAt != 8200 {
		t.Fatalf("Upload failed: %+v err=%v", uploaded, err)
	}
	page, err := client.List(t.Context(), "", 10)
	if err != nil || len(page.Data) != 1 || page.FirstID != "file-123" {
		t.Fatalf("List failed: %+v err=%v", page, err)
	}
	got, err := client.Retrieve(t.Context(), "file-123")
	if err != nil || got.Filename != "shot.png" {
		t.Fatalf("Retrieve failed: %+v err=%v", got, err)
	}
	if err := client.Delete(t.Context(), "file-123"); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
}

func TestDeepSeekUploadIndex_CommitGetRemove(t *testing.T) {
	t.Parallel()
	idx := NewDeepSeekUploadIndex(filepath.Join(t.TempDir(), "llm-deepseek", "files-v3.json"))
	scope := DeepSeekFileScope("https://api.deepseek.com/", "sk-digest")
	rec := DeepSeekUploadRecord{
		Scope:       scope,
		VariantID:   "sha256:abc",
		FileID:      "file-1",
		Bytes:       128,
		CreatedAtMs: 1000,
		ExpiresAtMs: 50_000,
	}
	win, accepted, err := idx.Commit(rec, 2000, 1000)
	if err != nil || !accepted || win.FileID != "file-1" {
		t.Fatalf("first Commit failed: win=%+v accepted=%v err=%v", win, accepted, err)
	}
	// Competing commit with same key loses while original is still reusable.
	comp := rec
	comp.FileID = "file-2"
	win2, accepted2, err := idx.Commit(comp, 2000, 1000)
	if err != nil || accepted2 || win2.FileID != "file-1" {
		t.Fatalf("expected second Commit to keep file-1: win=%+v accepted=%v err=%v", win2, accepted2, err)
	}
	// Within refresh margin -> not reusable
	if _, ok, _ := idx.Get(scope, "sha256:abc", 49_500, 1000); ok {
		t.Fatal("expected record inside refreshMargin to be expired for reuse")
	}
	// Exact removal works
	if err := idx.Remove(scope, [][2]string{{"sha256:abc", "file-1"}}); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := idx.Get(scope, "sha256:abc", 2000, 1000); ok {
		t.Fatal("expected removed record absent")
	}
}
