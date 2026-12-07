package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/googlephotos"
	"warreth.dev/gphotos2immich/pkg/immich"
	"warreth.dev/gphotos2immich/pkg/redact"
)

func TestTriggerSync(t *testing.T) {
	cfg := &config.Config{
		ApiKey:  "test-key",
		ApiURL:  "http://localhost:2283/api",
		DataDir: t.TempDir(),
	}

	app, err := New(cfg)
	if err != nil {
		t.Fatalf("failed to create app: %v", err)
	}

	// TriggerSync on idle app should send to channel without blocking
	app.TriggerSync()

	select {
	case <-app.syncCh:
		// success
	case <-time.After(50 * time.Millisecond):
		t.Fatal("expected syncCh to receive event")
	}

	// Multiple TriggerSync calls should not block even if channel full (buffer size 1)
	app.TriggerSync()
	app.TriggerSync()

	select {
	case <-app.syncCh:
		// drained one
	default:
		t.Fatal("expected channel to have event")
	}
}

func TestIsPermanentImmichError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"unauthorized", &immich.HTTPError{StatusCode: http.StatusUnauthorized}, true},
		{"not found", &immich.HTTPError{StatusCode: http.StatusNotFound}, true},
		{"rate limited", &immich.HTTPError{StatusCode: http.StatusTooManyRequests}, false},
		{"server error", &immich.HTTPError{StatusCode: http.StatusInternalServerError}, false},
		{"connection refused", errors.New("dial tcp: connection refused"), false},
		{"wrapped unauthorized", fmt.Errorf("request failed: %w", &immich.HTTPError{StatusCode: http.StatusUnauthorized}), true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isPermanentImmichError(tt.err); got != tt.want {
				t.Fatalf("isPermanentImmichError(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

func TestWaitForImmichSucceeds(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/users/me" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"user-1","name":"Test User"}`))
	}))
	defer server.Close()

	app := newTestApp(t, server.URL)
	id, name, err := app.waitForImmich(context.Background())
	if err != nil {
		t.Fatalf("connect failed: %v", err)
	}
	if id != "user-1" || name != "Test User" {
		t.Fatalf("got user %q (%q), want user-1 (Test User)", name, id)
	}
}

func TestWaitForImmichReturnsPermanentErrorWithoutRetrying(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		http.Error(w, `{"message":"Invalid API key"}`, http.StatusUnauthorized)
	}))
	defer server.Close()

	app := newTestApp(t, server.URL)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	start := time.Now()
	_, _, err := app.waitForImmich(ctx)
	if err == nil {
		t.Fatal("expected an error")
	}
	if requests != 1 {
		t.Fatalf("expected a permanent error not to be retried, got %d requests", requests)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("permanent error took %s, expected an immediate return", elapsed)
	}
}

func TestWaitForImmichRetriesTransientErrorsUntilCancelled(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		http.Error(w, "not ready", http.StatusServiceUnavailable)
	}))
	defer server.Close()

	app := newTestApp(t, server.URL)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	_, _, err := app.waitForImmich(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context deadline exceeded, got %v", err)
	}
	if requests == 0 {
		t.Fatal("expected at least one request")
	}
}

func TestBuildDescription(t *testing.T) {
	p := googlephotos.Photo{Photographer: "Alice", Description: "Holiday"}
	got := buildDescription(p, "Album")
	want := "Holiday\n\nPhotographer: Alice\n\nSource Album: Album"
	if got != want {
		t.Fatalf("buildDescription() = %q, want %q", got, want)
	}

	got = buildDescription(googlephotos.Photo{}, "Album")
	if got != "Source Album: Album" {
		t.Fatalf("empty description = %q", got)
	}
}

func TestDescriptionAlreadySet(t *testing.T) {
	if descriptionAlreadySet("", "Alice") {
		t.Fatal("empty description must not count as set")
	}
	if !descriptionAlreadySet("Photographer: Alice\n\nSource Album: x", "Alice") {
		t.Fatal("expected photographer match")
	}
	if !descriptionAlreadySet("My own caption", "Alice") {
		t.Fatal("user captions are left untouched and must not be queued")
	}
}

func TestResolveStateAsset(t *testing.T) {
	newApp := func(t *testing.T, mode string) *App {
		t.Helper()
		app := newTestApp(t, "http://localhost:2283/api")
		app.Cfg.DedupMode = mode
		return app
	}
	global := func(entries ...struct {
		id, name, typ string
	}) *immich.AssetIndex {
		index := immich.NewAssetIndex()
		for _, e := range entries {
			index.Add(e.id, e.name, e.typ, "")
		}
		return index
	}

	t.Run("no state entry", func(t *testing.T) {
		app := newApp(t, "safe")
		if _, action := app.resolveStateAsset(app.Config(), "gp_x", "gp_x", false, global()); action != stateNone {
			t.Fatalf("expected stateNone, got %v", action)
		}
	})

	t.Run("valid state entry", func(t *testing.T) {
		app := newApp(t, "safe")
		app.State.Set("gp_x", "img1")
		idx := global(struct{ id, name, typ string }{"img1", "gp_x.jpg", "IMAGE"})
		id, action := app.resolveStateAsset(app.Config(), "gp_x", "gp_x", false, idx)
		if action != stateUse || id != "img1" {
			t.Fatalf("expected stateUse img1, got %v %q", action, id)
		}
	})

	t.Run("deleted asset is skipped in safe mode", func(t *testing.T) {
		app := newApp(t, "safe")
		app.State.Set("gp_x", "gone")
		if _, action := app.resolveStateAsset(app.Config(), "gp_x", "gp_x", false, global()); action != stateSkip {
			t.Fatalf("expected stateSkip, got %v", action)
		}
	})

	t.Run("compressed replacement is adopted", func(t *testing.T) {
		app := newApp(t, "safe")
		app.State.Set("gp_x", "gone")
		idx := global(struct{ id, name, typ string }{"cmp1", "gp_x.cmp.jpg", "IMAGE"})
		id, action := app.resolveStateAsset(app.Config(), "gp_x", "gp_x", false, idx)
		if action != stateUse || id != "cmp1" {
			t.Fatalf("expected adopted cmp1, got %v %q", action, id)
		}
		if stored, _ := app.State.Get("gp_x"); stored != "cmp1" {
			t.Fatalf("state was not updated to replacement: %q", stored)
		}
	})

	t.Run("repair mode reuploads missing asset", func(t *testing.T) {
		app := newApp(t, "repair")
		app.State.Set("gp_x", "gone")
		if _, action := app.resolveStateAsset(app.Config(), "gp_x", "gp_x", false, global()); action != stateReupload {
			t.Fatalf("expected stateReupload, got %v", action)
		}
	})

	t.Run("fast mode trusts state", func(t *testing.T) {
		app := newApp(t, "fast")
		app.State.Set("gp_x", "gone")
		id, action := app.resolveStateAsset(app.Config(), "gp_x", "gp_x", false, global())
		if action != stateUse || id != "gone" {
			t.Fatalf("expected trusted state, got %v %q", action, id)
		}
	})

	t.Run("type mismatch is reprocessed", func(t *testing.T) {
		app := newApp(t, "safe")
		app.State.Set("gp_x", "vid1")
		idx := global(struct{ id, name, typ string }{id: "vid1", name: "gp_x.mov", typ: "VIDEO"})
		id, action := app.resolveStateAsset(app.Config(), "gp_x", "gp_x", false, idx)
		if action != stateReprocess || id != "vid1" {
			t.Fatalf("expected stateReprocess with vid1, got %v %q", action, id)
		}
	})

	for _, tc := range []struct {
		mode string
		want stateAction
	}{
		{config.DedupModeSafe, stateSkip},
		{config.DedupModeRepair, stateReupload},
		{config.DedupModeFast, stateUse},
	} {
		t.Run("missing global index in "+tc.mode+" mode", func(t *testing.T) {
			app := newApp(t, tc.mode)
			app.State.Set("gp_x", "gone")
			id, action := app.resolveStateAsset(app.Config(), "gp_x", "gp_x", false, nil)
			if action != tc.want || id != "gone" {
				t.Fatalf("want action %v for cached ID, got %v %q", tc.want, action, id)
			}
		})
	}
}

func TestApplyDescriptionUpdateWaitsForMetadata(t *testing.T) {
	var mu sync.Mutex
	gets := 0
	var updated string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			mu.Lock()
			gets++
			n := gets
			mu.Unlock()
			if n < 2 {
				w.Write([]byte(`{"id":"a1","hasMetadata":false}`))
				return
			}
			w.Write([]byte(`{"id":"a1","hasMetadata":true,"exifInfo":{"description":""}}`))
		case http.MethodPut:
			var body map[string]string
			json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			updated = body["description"]
			mu.Unlock()
			w.Write([]byte(`{}`))
		}
	}))
	defer server.Close()

	app := newTestApp(t, server.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	app.applyDescriptionUpdate(ctx, descriptionUpdate{
		client:          app.Client,
		assetID:         "a1",
		description:     "Photographer: Alice",
		waitForMetadata: true,
		force:           true,
	})

	mu.Lock()
	defer mu.Unlock()
	if updated != "Photographer: Alice" {
		t.Fatalf("expected description update, got %q", updated)
	}
	if gets < 2 {
		t.Fatalf("expected metadata polling, got %d GETs", gets)
	}
}

func TestApplyDescriptionUpdateLeavesUserCaption(t *testing.T) {
	var mu sync.Mutex
	puts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			w.Write([]byte(`{"id":"a1","hasMetadata":true,"exifInfo":{"description":"My own caption"}}`))
		case http.MethodPut:
			mu.Lock()
			puts++
			mu.Unlock()
			w.Write([]byte(`{}`))
		}
	}))
	defer server.Close()

	app := newTestApp(t, server.URL)
	app.applyDescriptionUpdate(context.Background(), descriptionUpdate{
		client:      app.Client,
		assetID:     "a1",
		description: "Photographer: Alice",
	})

	mu.Lock()
	defer mu.Unlock()
	if puts != 0 {
		t.Fatalf("user-edited description must not be overwritten, got %d PUTs", puts)
	}
}

func newTestApp(t *testing.T, apiURL string) *App {
	t.Helper()
	app, err := New(&config.Config{
		ApiKey:  "test-key",
		ApiURL:  apiURL,
		DataDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("failed to create app: %v", err)
	}
	return app
}

func TestImmichClientForSelectsAlbumAccount(t *testing.T) {
	primary := immich.NewClient("http://immich.local/api", "primary-key", 1)
	app := &App{
		Cfg: &config.Config{
			ApiURL:  "http://immich.local/api",
			Workers: 2,
			Accounts: []config.AccountMapping{
				{ID: "acc-1", ImmichUserID: "owner-1", ImmichAPIKey: "key-1"},
				{ID: "acc-2", ImmichUserID: "owner-2"},
			},
		},
		Client: primary,
	}

	tests := []struct {
		name      string
		account   string
		wantKey   string
		wantSame  bool
		wantError bool
	}{
		{name: "no album account keeps the primary client", wantSame: true},
		{name: "mapping id", account: "acc-1", wantKey: "key-1"},
		{name: "immich user id", account: "owner-1", wantKey: "key-1"},
		{name: "trimmed and case insensitive", account: " ACC-1 ", wantKey: "key-1"},
		{name: "mapping without a key fails", account: "acc-2", wantError: true},
		{name: "unknown mapping fails", account: "missing", wantError: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := app.immichClientFor(app.Config(), config.GooglePhotosConfig{ImmichAccountID: tt.account})
			if (err != nil) != tt.wantError {
				t.Fatalf("client error = %v, want error %v", err, tt.wantError)
			}
			if tt.wantError {
				return
			}
			if tt.wantSame {
				if got != primary {
					t.Fatalf("expected the primary client, got %#v", got)
				}
				return
			}
			if got == primary {
				t.Fatal("expected a dedicated client")
			}
			if got.APIKey != tt.wantKey || got.APIURL != "http://immich.local/api" {
				t.Fatalf("client = %q %q", got.APIURL, got.APIKey)
			}
		})
	}

}

func TestPrefetchAlbumAssetsUsesGivenClient(t *testing.T) {
	var keys []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keys = append(keys, r.Header.Get("x-api-key"))
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/albums/album-1" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(`{"id":"album-1","albumName":"Album","assets":[
			{"id":"a1","originalFileName":"gp_one.jpg","type":"IMAGE"},
			{"id":"a2","originalFileName":"gp_two.jpg","type":"IMAGE"}
		]}`))
	}))
	defer server.Close()

	app := newTestApp(t, server.URL)
	albumClient := immich.NewClient(server.URL, "album-key", 1)

	index, err := app.prefetchAlbumAssets(context.Background(), "album-1", &importOwner{client: albumClient})
	if err != nil {
		t.Fatal(err)
	}
	if index.Count != 2 {
		t.Fatalf("index count = %d", index.Count)
	}
	if len(keys) != 1 || keys[0] != "album-key" {
		t.Fatalf("keys = %#v", keys)
	}
}

func TestResolveAlbumIDCreatesWithGivenClient(t *testing.T) {
	var keys []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keys = append(keys, r.Header.Get("x-api-key"))
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost || r.URL.Path != "/albums" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(`{"id":"new-album","albumName":"Album"}`))
	}))
	defer server.Close()

	app := newTestApp(t, server.URL)
	albumClient := immich.NewClient(server.URL, "album-key", 1)

	id, err := app.resolveAlbumID(context.Background(), config.GooglePhotosConfig{}, "Album", "", app.Logger, &importOwner{client: albumClient})
	if err != nil {
		t.Fatal(err)
	}
	if id != "new-album" {
		t.Fatalf("album id = %q", id)
	}
	if len(keys) != 1 || keys[0] != "album-key" {
		t.Fatalf("keys = %#v", keys)
	}

	// A configured album id never calls Immich.
	keys = nil
	app.resolveAlbumID(context.Background(), config.GooglePhotosConfig{ImmichAlbumID: "album-9"}, "Album", "", app.Logger, &importOwner{client: albumClient})
	if len(keys) != 0 {
		t.Fatalf("keys = %#v", keys)
	}
}

func TestResolveAlbumIDMatchesCaseInsensitively(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		http.Error(w, "must not create a second album", http.StatusInternalServerError)
	}))
	defer server.Close()

	app := newTestApp(t, server.URL)
	albumClient := immich.NewClient(server.URL, "album-key", 1)
	cache := []immich.Album{
		{Id: "album-1", AlbumName: " Summer 2024 "},
		{Id: "album-2", AlbumName: "Winter"},
	}

	id, err := app.resolveAlbumID(context.Background(), config.GooglePhotosConfig{}, "summer 2024", "", app.Logger, &importOwner{client: albumClient, albums: cache})
	if err != nil {
		t.Fatal(err)
	}
	if id != "album-1" {
		t.Fatalf("album id = %q, want the cached album", id)
	}
	if requests != 0 {
		t.Fatalf("requests = %d, want no create call", requests)
	}
}

func TestNeedsRestart(t *testing.T) {
	base := func() *config.Config {
		return &config.Config{
			ApiURL:  "http://immich/api",
			ApiKey:  "key",
			DataDir: "./data",
			GoogleUpload: config.GoogleUploadConfig{
				GotohpBinary:   "gotohp-cli",
				GotohpConfig:   "./data/gotohp.config",
				WebCookiesFile: "./data/cookies.txt",
			},
		}
	}

	tests := []struct {
		name   string
		change func(*config.Config)
		want   bool
	}{
		{name: "no change", change: func(*config.Config) {}, want: false},
		{name: "api url", change: func(c *config.Config) { c.ApiURL = "http://new/api" }, want: true},
		{name: "api key", change: func(c *config.Config) { c.ApiKey = "new" }, want: true},
		{name: "data dir", change: func(c *config.Config) { c.DataDir = "./other" }, want: true},
		{name: "gotohp binary", change: func(c *config.Config) { c.GoogleUpload.GotohpBinary = "/app/gotohp" }, want: true},
		{name: "gotohp config", change: func(c *config.Config) { c.GoogleUpload.GotohpConfig = "./x" }, want: true},
		{name: "cookies file", change: func(c *config.Config) { c.GoogleUpload.WebCookiesFile = "./x" }, want: true},
		{name: "upload threads", change: func(c *config.Config) { c.GoogleUpload.Threads = 4 }, want: true},
		{name: "debug", change: func(c *config.Config) { c.Debug = true }, want: false},
		{name: "workers", change: func(c *config.Config) { c.Workers = 4 }, want: false},
		{name: "dedup mode", change: func(c *config.Config) { c.DedupMode = "fast" }, want: false},
		{name: "notifications", change: func(c *config.Config) { c.Notifications.Immich = true }, want: false},
		{name: "accounts", change: func(c *config.Config) {
			c.Accounts = []config.AccountMapping{{ID: "acc-1", ImmichUserID: "u1"}}
		}, want: false},
		{name: "albums", change: func(c *config.Config) {
			c.GooglePhotos = []config.GooglePhotosConfig{{URL: "https://photos.app.goo.gl/x"}}
		}, want: false},
		{name: "upload schedule", change: func(c *config.Config) { c.GoogleUpload.Enabled = true }, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			old := base()
			updated := base()
			tt.change(updated)
			if got := NeedsRestart(old, updated); got != tt.want {
				t.Fatalf("NeedsRestart() = %v, want %v", got, tt.want)
			}
		})
	}

	if !NeedsRestart(nil, base()) || !NeedsRestart(base(), nil) {
		t.Fatal("a missing configuration must need a restart")
	}
}

func TestUpdateConfigAppliesLiveAndSignalsSchedule(t *testing.T) {
	app := newTestApp(t, "http://localhost:2283/api")
	initial := app.Config()

	updated := &config.Config{
		ApiKey:  "test-key",
		ApiURL:  "http://localhost:2283/api",
		DataDir: initial.DataDir,
		Debug:   true,
		Accounts: []config.AccountMapping{{
			ID: "acc-1", ImmichUserID: "u1", Name: "Lotte",
		}},
		GooglePhotos: []config.GooglePhotosConfig{{
			URL: "https://photos.app.goo.gl/x", SyncInterval: "1h",
		}},
	}
	app.UpdateConfig(updated)

	if app.Config() != updated {
		t.Fatal("Config() did not return the updated pointer")
	}
	if len(app.SyncBack.Accounts()) != 1 || app.SyncBack.Accounts()[0].ID != "acc-1" {
		t.Fatalf("syncback accounts = %#v", app.SyncBack.Accounts())
	}

	select {
	case <-app.configCh:
		// The schedule loop is woken to reconcile the album list.
	case <-time.After(time.Second):
		t.Fatal("expected a config change signal")
	}
}

func TestNewLoggerRedactsConfigSecrets(t *testing.T) {
	t.Setenv(redact.EnvVar, "")
	t.Cleanup(func() { redact.SetSecrets(nil) })

	cfg := &config.Config{
		ApiKey: "immich-secret-key",
		Notifications: config.NotificationsConfig{
			Ntfy: config.NtfyConfig{Token: "ntfy-secret-token"},
		},
	}
	redact.SetSecrets(cfg.SensitiveValues())

	var buf bytes.Buffer
	logger := newLogger(&buf, slog.LevelInfo)
	logger.Warn("Connection failed",
		"error", fmt.Errorf("request with key immich-secret-key failed"),
		"note", "ntfy-secret-token",
	)

	out := buf.String()
	for _, secret := range []string{"immich-secret-key", "ntfy-secret-token"} {
		if strings.Contains(out, secret) {
			t.Fatalf("secret %q survived the logger: %s", secret, out)
		}
	}
	if !strings.Contains(out, redact.Placeholder) {
		t.Fatalf("logger output missing redaction placeholder: %s", out)
	}
}

func TestNewAndUpdateConfigRegisterSecrets(t *testing.T) {
	t.Setenv(redact.EnvVar, "")
	t.Cleanup(func() { redact.SetSecrets(nil) })

	cfg := &config.Config{
		ApiKey:  "first-secret-key",
		ApiURL:  "http://localhost:2283/api",
		DataDir: t.TempDir(),
	}
	application, err := New(cfg)
	if err != nil {
		t.Fatalf("New() = %v", err)
	}
	if got := redact.String("first-secret-key"); strings.Contains(got, "first-secret-key") {
		t.Fatalf("New() did not register the API key: %q", got)
	}

	rotated := &config.Config{
		ApiKey:  "rotated-secret-key",
		ApiURL:  cfg.ApiURL,
		DataDir: cfg.DataDir,
	}
	application.UpdateConfig(rotated)
	if got := redact.String("rotated-secret-key"); strings.Contains(got, "rotated-secret-key") {
		t.Fatalf("UpdateConfig() did not register the rotated key: %q", got)
	}
}

func TestCreateNewAlbumKeepsItsOwnDestination(t *testing.T) {
	var creates int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		creates++
		fmt.Fprintf(w, `{"id":"new-album-%d","albumName":"Holiday"}`, creates)
	}))
	defer server.Close()
	application := newTestApp(t, server.URL)
	owner := &importOwner{
		client: application.Client,
		scope:  "owner-scope",
		albums: []immich.Album{{Id: "existing", AlbumName: "Holiday"}},
	}
	ac := config.GooglePhotosConfig{URL: "https://photos.google.com/share/test", CreateNewAlbum: true}
	for range 2 {
		id, err := application.resolveAlbumID(context.Background(), ac, "Holiday", "", application.Logger, owner)
		if id != "new-album-1" || err != nil {
			t.Fatalf("destination = %q, %v", id, err)
		}
	}
	if creates != 1 || len(application.State.AssetIDs()) != 0 {
		t.Fatalf("creates = %d, imported assets = %v", creates, application.State.AssetIDs())
	}
	application.State.Set("asset/owner-scope/gp_fixture", "preserved-asset")
	id, err := application.resolveAlbumID(context.Background(), ac, "Holiday", "after-reset", application.Logger, owner)
	if err != nil || id != "new-album-2" || creates != 2 {
		t.Fatalf("destination after reset = %q, %v; creates = %d", id, err, creates)
	}
	if !application.State.AssetIDs()["preserved-asset"] {
		t.Fatal("new destination generation discarded asset dedup state")
	}
}

func TestImportMembershipUsesSelectedAccountAndReportsFailure(t *testing.T) {
	var keys []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/albums/target":
			fmt.Fprint(w, `{"id":"target","assets":[{"id":"other","type":"IMAGE","originalFileName":"other.jpg"}]}`)
		case r.Method == http.MethodPut && r.URL.Path == "/albums/target/assets":
			keys = append(keys, r.Header.Get("x-api-key"))
			fmt.Fprint(w, `[{"id":"asset-1","success":false,"error":"no_permission"}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	application := newTestApp(t, server.URL)
	index := immich.NewAssetIndex()
	index.Add("asset-1", "gp_photo.jpg", "IMAGE", "")
	owner := &importOwner{client: immich.NewClient(server.URL, "selected-key", 1), id: "owner-1", scope: "scope", assets: index}
	album := &googlephotos.Album{Title: "Holiday", Photos: []googlephotos.Photo{{ID: "photo"}}}
	ac := config.GooglePhotosConfig{ImmichAlbumID: "target"}
	result := application.importAlbum(context.Background(), application.Config(), ac, owner, album, application.Logger)
	if result.Err == nil || !strings.Contains(result.Err.Error(), "membership incomplete") {
		t.Fatalf("expected incomplete membership, got %+v", result)
	}
	if len(keys) != 2 || keys[0] != "selected-key" || keys[1] != "selected-key" {
		t.Fatalf("expected a retry using the selected account, got %v", keys)
	}
	if id, ok := application.State.Get("asset/scope/gp_photo"); !ok || id != "asset-1" {
		t.Fatalf("membership failure lost dedup ID: %q, %t", id, ok)
	}
}

func TestMotionPhotoChecksumCheckAvoidsAnUnattachedSidecar(t *testing.T) {
	for _, withExistingLink := range []bool{false, true} {
		name := "metadata updates disabled"
		if withExistingLink {
			name = "existing pairing preserved"
		}
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("x-api-key") != "selected-key" {
					t.Errorf("request used the wrong import key")
				}
				switch r.Method + " " + r.URL.Path {
				case "POST /assets/bulk-upload-check":
					var check struct {
						Assets []struct{ ID, Checksum string }
					}
					if err := json.NewDecoder(r.Body).Decode(&check); err != nil ||
						len(check.Assets) != 1 || check.Assets[0].ID != "still" ||
						check.Assets[0].Checksum != "a9993e364706816aba3e25717850c26c9cd0d89d" {
						t.Errorf("incorrect checksum check payload: %+v, %v", check, err)
					}
					fmt.Fprint(w, `{"results":[{"id":"still","action":"reject","reason":"duplicate","assetId":"existing"}]}`)
				case "GET /assets/existing":
					if !withExistingLink {
						t.Error("metadata-disabled duplicate triggered an asset read")
					}
					fmt.Fprint(w, `{"id":"existing","ownerId":"owner-1","livePhotoVideoId":"already-linked"}`)
				default:
					t.Errorf("duplicate still unexpectedly caused %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			application := newTestApp(t, server.URL)
			application.Cfg.UpdateExistingMetadata = withExistingLink
			owner := &importOwner{client: immich.NewClient(server.URL, "selected-key", 1), id: "owner-1"}
			media := googlephotos.ItemMedia{Data: []byte("abc"), VideoData: []byte("paired video"), Ext: ".jpg", VideoExt: ".mov"}
			id, duplicate, sent, err := application.uploadMotionPhoto(context.Background(), application.Config(), owner,
				media, "gp_fixture", time.Now(), "")
			if err != nil || id != "existing" || !duplicate || sent != 0 {
				t.Fatalf("id=%q duplicate=%t bytes=%d error=%v", id, duplicate, sent, err)
			}
		})
	}
}

func TestNewMotionPhotoKeepsUploadTimePairing(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /assets/bulk-upload-check":
			fmt.Fprint(w, `{"results":[{"id":"still","action":"accept"}]}`)
		case "POST /assets":
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Error(err)
				http.Error(w, "bad fixture upload", http.StatusBadRequest)
				return
			}
			if r.FormValue("visibility") == "hidden" {
				w.WriteHeader(http.StatusCreated)
				fmt.Fprint(w, `{"id":"video-id","status":"created"}`)
				return
			}
			if got := r.FormValue("livePhotoVideoId"); got != "video-id" {
				t.Errorf("still linked to %q, want video-id", got)
			}
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"id":"still-id","status":"created"}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	application := newTestApp(t, server.URL)
	owner := &importOwner{client: application.Client, id: "owner-1"}
	media := googlephotos.ItemMedia{Data: []byte("abc"), VideoData: []byte("paired video"), Ext: ".jpg", VideoExt: ".mov"}
	id, duplicate, sent, err := application.uploadMotionPhoto(context.Background(), application.Config(), owner,
		media, "gp_fixture", time.Now(), "")
	if err != nil || id != "still-id" || duplicate || sent != int64(len(media.Data)+len(media.VideoData)) {
		t.Fatalf("id=%q duplicate=%t bytes=%d error=%v", id, duplicate, sent, err)
	}
}

func TestImportMembershipContinuesWhileAnotherAssetWaitsForRetry(t *testing.T) {
	var batches [][]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /albums/target":
			fmt.Fprint(w, `{"id":"target","assets":[{"id":"other","type":"IMAGE","originalFileName":"other.jpg"}]}`)
		case "PUT /albums/target/assets":
			var request struct{ IDs []string }
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
				return
			}
			batches = append(batches, request.IDs)
			results := make([]map[string]any, 0, len(request.IDs))
			for _, id := range request.IDs {
				results = append(results, map[string]any{"id": id, "success": id != "denied", "error": "no_permission"})
			}
			json.NewEncoder(w).Encode(results)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	application := newTestApp(t, server.URL)
	index := immich.NewAssetIndex()
	index.Add("denied", "gp_first.jpg", "IMAGE", "")
	index.Add("accepted", "gp_second.jpg", "IMAGE", "")
	owner := &importOwner{client: application.Client, id: "owner-1", scope: "scope", assets: index}
	album := &googlephotos.Album{Title: "Holiday", Photos: []googlephotos.Photo{{ID: "first"}, {ID: "second"}}}
	result := application.importAlbum(context.Background(), application.Config(), config.GooglePhotosConfig{ImmichAlbumID: "target"},
		owner, album, application.Logger)
	if result.Err == nil || fmt.Sprint(batches) != "[[denied] [accepted] [denied]]" {
		t.Fatalf("run must report unresolved membership and retry only the failed asset: %+v, batches %v", result, batches)
	}
}

func TestMotionPhotoDoesNotReuseATrashedStill(t *testing.T) {
	for _, preflightReportsTrash := range []bool{false, true} {
		name := "detail reports trash"
		if preflightReportsTrash {
			name = "preflight reports trash"
		}
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "POST /assets/bulk-upload-check":
					fmt.Fprintf(w, `{"results":[{"id":"still","action":"reject","reason":"duplicate","assetId":"existing","isTrashed":%t}]}`, preflightReportsTrash)
				case "GET /assets/existing":
					if preflightReportsTrash {
						t.Error("known trashed asset triggered an additional read")
					}
					fmt.Fprint(w, `{"id":"existing","ownerId":"owner-1","isTrashed":true}`)
				default:
					t.Errorf("trashed still triggered %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			application := newTestApp(t, server.URL)
			application.Cfg.UpdateExistingMetadata = !preflightReportsTrash
			owner := &importOwner{client: application.Client, id: "owner-1"}
			media := googlephotos.ItemMedia{Data: []byte("abc"), VideoData: []byte("paired video"), Ext: ".jpg", VideoExt: ".mov"}
			id, duplicate, sent, err := application.uploadMotionPhoto(context.Background(), application.Config(), owner,
				media, "gp_fixture", time.Now(), "")
			if err == nil || !strings.Contains(err.Error(), "in trash") || id != "" || duplicate || sent != 0 {
				t.Fatalf("trashed still was reported as recovered: id=%q duplicate=%t bytes=%d error=%v", id, duplicate, sent, err)
			}
		})
	}
}

func TestPlainStillWaitsForMotionPairingForTheSameOwnerAndContent(t *testing.T) {
	preflightStarted := make(chan struct{})
	releasePreflight := make(chan struct{})
	plainRequest := make(chan struct{}, 1)
	var release sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /assets/bulk-upload-check":
			close(preflightStarted)
			<-releasePreflight
			fmt.Fprint(w, `{"results":[{"id":"still","action":"accept"}]}`)
		case "POST /assets":
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Error(err)
				http.Error(w, "bad fixture upload", http.StatusBadRequest)
				return
			}
			switch {
			case r.FormValue("visibility") == "hidden":
				w.WriteHeader(http.StatusCreated)
				fmt.Fprint(w, `{"id":"video-id","status":"created"}`)
			case r.FormValue("livePhotoVideoId") == "video-id":
				w.WriteHeader(http.StatusCreated)
				fmt.Fprint(w, `{"id":"paired-id","status":"created"}`)
			default:
				plainRequest <- struct{}{}
				fmt.Fprint(w, `{"id":"paired-id","status":"duplicate"}`)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	defer release.Do(func() { close(releasePreflight) })
	application := newTestApp(t, server.URL)
	owner := &importOwner{client: application.Client, id: "owner-1"}
	media := googlephotos.ItemMedia{Data: []byte("same still"), VideoData: []byte("paired video"), Ext: ".jpg", VideoExt: ".mov"}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	motionDone := make(chan error, 1)
	go func() {
		_, _, _, err := application.uploadMotionPhoto(ctx, application.Config(), owner, media, "gp_motion", time.Now(), "")
		motionDone <- err
	}()
	select {
	case <-preflightStarted:
	case <-ctx.Done():
		t.Fatal("motion worker did not reach preflight")
	}
	plainDone := make(chan error, 1)
	plainStarted := make(chan struct{})
	go func() {
		close(plainStarted)
		_, _, err := application.uploadStill(ctx, owner, media.Data, "gp_plain.jpg", time.Now(), "")
		plainDone <- err
	}()
	<-plainStarted
	select {
	case <-plainRequest:
		t.Fatal("plain still reached Immich while the motion preflight was pending")
	case <-time.After(100 * time.Millisecond):
	}
	release.Do(func() { close(releasePreflight) })
	if err := <-motionDone; err != nil {
		t.Fatal(err)
	}
	if err := <-plainDone; err != nil {
		t.Fatal(err)
	}
	select {
	case <-plainRequest:
	default:
		t.Fatal("plain still did not proceed after pairing")
	}
}
