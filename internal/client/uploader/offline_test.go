package uploader

import (
	"errors"
	"net/http"
	"path/filepath"
	"testing"

	"qoder-codecount/internal/client/config"
	"qoder-codecount/internal/client/store"
)

type offlineTransport struct{ calls int }

func (f *offlineTransport) RoundTrip(*http.Request) (*http.Response, error) {
	f.calls++
	return nil, errors.New("offline")
}

func TestOfflineFlushReleasesUnattemptedItems(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "local.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	f := &offlineTransport{}
	old := http.DefaultTransport
	http.DefaultTransport = f
	defer func() { http.DefaultTransport = old }()
	for i := 0; i < 50; i++ {
		if err := st.EnqueueUpload("/api/v1/commits", map[string]int{"i": i}); err != nil {
			t.Fatal(err)
		}
	}
	sent, failed, err := Flush(st, config.Config{ServerURL: "https://offline.invalid"})
	if err != nil || sent != 0 || failed != 2 || f.calls != 2 {
		t.Fatalf("%d sent %d failed %d calls %v", sent, failed, f.calls, err)
	}
	if n, err := st.QueueCount(); err != nil || n != 50 {
		t.Fatalf("lost items: %d %v", n, err)
	}
	items, err := st.PendingUploads(50)
	if err != nil || len(items) != 48 || items[0].ID != 3 || items[0].Attempts != 0 {
		t.Fatalf("unattempted items not ready: %d %v", len(items), err)
	}
}
