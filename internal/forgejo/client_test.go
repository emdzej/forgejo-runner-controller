package forgejo

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func newTestClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("admin-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return New(srv.URL+"/", tokenFile, srv.Client())
}

func TestWaitingJobs(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/admin/actions/runners/jobs" || r.URL.Query().Get("labels") != "docker,big" {
			t.Errorf("unexpected request %s", r.URL)
		}
		if r.Header.Get("Authorization") != "token admin-token" {
			t.Errorf("authorization %q", r.Header.Get("Authorization"))
		}
		_ = json.NewEncoder(w).Encode([]Job{{ID: 1, Status: "waiting"}, {ID: 2, Status: "running"}})
	})
	jobs, err := c.WaitingJobs(t.Context(), []string{"docker", "big"})
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].ID != 1 {
		t.Errorf("jobs %+v, want only the waiting one", jobs)
	}
}

func TestRegisterRunner(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/admin/actions/runners" || body["ephemeral"] != true || body["name"] != "r1" {
			t.Errorf("unexpected request %s %s %v", r.Method, r.URL, body)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id": 7, "uuid": "u", "token": "t"}`))
	})
	reg, err := c.RegisterRunner(t.Context(), "r1", "d", true)
	if err != nil {
		t.Fatal(err)
	}
	if *reg != (Registration{ID: 7, UUID: "u", Token: "t"}) {
		t.Errorf("registration %+v", reg)
	}
}

func TestNotFound(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	if _, err := c.GetRunner(t.Context(), 1); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetRunner: %v, want ErrNotFound", err)
	}
	if err := c.DeleteRunner(t.Context(), 1); err != nil {
		t.Errorf("DeleteRunner of a missing runner: %v", err)
	}
}

func TestListRunnersPages(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		n := 50
		if r.URL.Query().Get("page") == "2" {
			n = 3
		}
		_ = json.NewEncoder(w).Encode(make([]Runner, n))
	})
	runners, err := c.ListRunners(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(runners) != 53 {
		t.Errorf("%d runners, want 53", len(runners))
	}
}

func TestErrorStatus(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "token does not have required scope", http.StatusForbidden)
	})
	_, err := c.ListRunners(t.Context())
	if err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("error %v", err)
	}
}
