package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/googlephotos"
	"warreth.dev/gphotos2immich/pkg/immich"
)

func TestNativeDuplicateMembershipRetriesAfterSearchMiss(t *testing.T) {
	var recovered atomic.Bool
	var reads, adds atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("x-api-key"); got != "selected-key" {
			t.Errorf("request %s used the wrong import key", r.URL.Path)
			http.Error(w, "wrong account", http.StatusForbidden)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/assets/existing":
			reads.Add(1)
			fmt.Fprint(w, `{"id":"existing","ownerId":"owner-1","type":"IMAGE","originalFileName":"camera.jpg"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/albums/target":
			fmt.Fprint(w, `{"id":"target","assets":[{"id":"other","type":"IMAGE","originalFileName":"other.jpg"}]}`)
		case r.Method == http.MethodPut && r.URL.Path == "/albums/target/assets":
			adds.Add(1)
			if recovered.Load() {
				fmt.Fprint(w, `[{"id":"existing","success":true}]`)
			} else {
				fmt.Fprint(w, `[{"id":"existing","success":false,"error":"no_permission"}]`)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	application := newTestApp(t, server.URL)
	application.Cfg.DedupMode = config.DedupModeSafe
	owner := &importOwner{
		client: immich.NewClient(server.URL, "selected-key", 1),
		id:     "owner-1", scope: "scope", assets: immich.NewAssetIndex(),
	}
	// A prior upload returned an existing native Immich asset instead of
	// creating a gp_ asset. The owner index cannot find its original name.
	application.State.Set("asset/scope/gp_photo", "existing")
	album := &googlephotos.Album{Title: "Holiday", Photos: []googlephotos.Photo{{ID: "photo"}}}
	ac := config.GooglePhotosConfig{ImmichAlbumID: "target"}
	run := func() albumRunResult {
		return application.importAlbum(context.Background(), application.Config(), ac, owner, album, application.Logger)
	}
	first := run()
	if first.Err == nil || adds.Load() != 2 {
		t.Fatalf("first run must attempt and report rejected membership, got %+v and %d adds", first, adds.Load())
	}
	recovered.Store(true)
	second := run()
	if second.Err != nil || second.Failed != 0 || adds.Load() != 3 || reads.Load() != 2 {
		t.Fatalf("second run must resolve the existing ID and retry membership, got %+v, %d adds and %d lookups",
			second, adds.Load(), reads.Load())
	}
}

func TestScopedAssetVerificationRespectsDeletionAndOwnership(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		asset   string
		wantErr bool
	}{
		{name: "safe mode respects a confirmed deletion", status: http.StatusNotFound},
		{
			name: "safe mode respects the trash flag", status: http.StatusOK,
			asset: `{"id":"existing","ownerId":"owner-1","type":"IMAGE","isTrashed":true}`,
		},
		{
			name: "safe mode skips an unavailable Immich v3 asset", status: http.StatusBadRequest,
			asset: `{"message":"Not found or no asset.read access"}`,
		},
		{
			name: "safe mode skips an asset removed during a read", status: http.StatusBadRequest,
			asset: `{"message":"Asset not found"}`,
		},
		{
			name: "an unrelated bad request leaves the item unresolved", status: http.StatusBadRequest,
			asset: `{"message":"unexpected bad request"}`, wantErr: true,
		},
		{
			name: "scope does not authorize an asset owned by someone else", status: http.StatusOK,
			asset: `{"id":"existing","ownerId":"someone-else","type":"IMAGE"}`, wantErr: true,
		},
		{name: "permission failure leaves the item unresolved", status: http.StatusForbidden, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var reads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/assets/existing" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				reads.Add(1)
				w.WriteHeader(tt.status)
				fmt.Fprint(w, tt.asset)
			}))
			defer server.Close()
			application := newTestApp(t, server.URL)
			application.Cfg.DedupMode = config.DedupModeSafe
			owner := &importOwner{client: application.Client, id: "owner-1", scope: "scope", assets: immich.NewAssetIndex()}
			application.State.Set("asset/scope/gp_photo", "existing")
			id, uploaded, _, _, err := application.processItem(context.Background(), application.Config(), owner,
				googlephotos.Photo{ID: "photo"}, "Holiday", immich.NewAssetIndex())
			if (err != nil) != tt.wantErr || id != "" || uploaded || reads.Load() != 1 {
				t.Fatalf("id=%q, uploaded=%t, err=%v, reads=%d; want error=%t", id, uploaded, err, reads.Load(), tt.wantErr)
			}
			if id, _ := application.State.Get("asset/scope/gp_photo"); id != "existing" {
				t.Fatalf("verification unexpectedly changed the saved ID to %q", id)
			}
		})
	}
}

func TestSafeModeDoesNotReimportAnUnverifiableLegacyAsset(t *testing.T) {
	var reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/assets/deleted" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		reads.Add(1)
		http.NotFound(w, r)
	}))
	defer server.Close()
	application := newTestApp(t, server.URL)
	application.Cfg.DedupMode = config.DedupModeSafe
	owner := &importOwner{client: application.Client, id: "owner-1", scope: "scope", assets: immich.NewAssetIndex()}
	application.State.Set("gp_photo", "deleted")
	id, uploaded, _, _, err := application.processItem(context.Background(), application.Config(), owner,
		googlephotos.Photo{ID: "photo"}, "Holiday", immich.NewAssetIndex())
	if id != "" || uploaded || err == nil || !strings.Contains(err.Error(), "cached legacy") || reads.Load() != 1 {
		t.Fatalf("expected unresolved legacy ownership, got id=%q uploaded=%t err=%v reads=%d", id, uploaded, err, reads.Load())
	}
}

func TestSkipVideosPreventsNativeDuplicateMembership(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("known skipped video triggered %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}))
	defer server.Close()
	application := newTestApp(t, server.URL)
	application.Cfg.SkipVideos = true
	owner := &importOwner{client: application.Client, id: "owner-1", scope: "scope", assets: immich.NewAssetIndex()}
	application.State.Set("asset/scope/gp_video", "existing")
	id, uploaded, _, _, err := application.processItem(context.Background(), application.Config(), owner,
		googlephotos.Photo{ID: "video", IsVideo: true}, "Holiday", immich.NewAssetIndex())
	if id != "" || uploaded || err != nil {
		t.Fatalf("known skipped video returned id=%q uploaded=%t error=%v", id, uploaded, err)
	}
}

func TestCachedNativeDuplicateAlreadyInAlbumNeedsNoMembershipWrite(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/assets/existing" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"id":"existing","ownerId":"owner-1","type":"IMAGE","originalFileName":"camera.jpg"}`)
	}))
	defer server.Close()
	application := newTestApp(t, server.URL)
	owner := &importOwner{client: application.Client, id: "owner-1", scope: "scope", assets: immich.NewAssetIndex()}
	application.State.Set("asset/scope/gp_photo", "existing")
	album := immich.NewAssetIndex()
	album.Add("existing", "camera.jpg", "IMAGE", "")
	id, uploaded, _, _, err := application.processItem(context.Background(), application.Config(), owner,
		googlephotos.Photo{ID: "photo"}, "Holiday", album)
	if id != "" || uploaded || err != nil {
		t.Fatalf("existing member requested a membership write: id=%q uploaded=%t error=%v", id, uploaded, err)
	}
}

func TestVerifiedLegacyTrashSurvivesItsPurge(t *testing.T) {
	var purged atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/assets/deleted" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if purged.Load() {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"id":"deleted","ownerId":"owner-1","type":"IMAGE","isTrashed":true}`)
	}))
	defer server.Close()
	application := newTestApp(t, server.URL)
	application.Cfg.DedupMode = config.DedupModeSafe
	owner := &importOwner{client: application.Client, id: "owner-1", scope: "scope"}
	application.State.Set("gp_photo", "deleted")
	run := func(app *App) {
		id, uploaded, _, _, err := app.processItem(context.Background(), app.Config(), owner,
			googlephotos.Photo{ID: "photo"}, "Holiday", immich.NewAssetIndex())
		if id != "" || uploaded || err != nil {
			t.Fatalf("verified deletion should be skipped, got id=%q uploaded=%t error=%v", id, uploaded, err)
		}
	}
	run(application)
	if err := application.State.Save(); err != nil {
		t.Fatal(err)
	}
	purged.Store(true)
	reloaded, err := New(application.Config())
	if err != nil {
		t.Fatal(err)
	}
	run(reloaded)
	if id, ok := reloaded.State.Get("asset/scope/gp_photo"); !ok || id != "deleted" {
		t.Fatalf("verified deletion was not retained: %q, %t", id, ok)
	}
}

func TestScopedStateUsesAssetReadWhenSearchIsUnavailable(t *testing.T) {
	tests := []struct {
		name, mode, body, wantID, wantError string
		status                              int
	}{
		{
			name: "safe mode reuses a verified active asset", mode: config.DedupModeSafe,
			body: `{"id":"cached","ownerId":"owner-1","type":"IMAGE"}`, status: http.StatusOK, wantID: "cached",
		},
		{
			name: "repair mode reuses a verified active asset", mode: config.DedupModeRepair,
			body: `{"id":"cached","ownerId":"owner-1","type":"IMAGE"}`, status: http.StatusOK, wantID: "cached",
		},
		{
			name: "repair mode tries the source instead of reusing trash", mode: config.DedupModeRepair,
			body: `{"id":"cached","ownerId":"owner-1","type":"IMAGE","isTrashed":true}`, status: http.StatusOK,
			wantError: "error downloading item",
		},
		{
			name: "safe mode reports unknown read failures", mode: config.DedupModeSafe,
			status: http.StatusForbidden, wantError: "verify cached Immich asset",
		},
		{
			name: "repair mode reports unknown read failures", mode: config.DedupModeRepair,
			status: http.StatusForbidden, wantError: "verify cached Immich asset",
		},
		{
			name: "safe mode rejects an asset owned by someone else", mode: config.DedupModeSafe,
			body: `{"id":"cached","ownerId":"other-owner","type":"IMAGE"}`, status: http.StatusOK,
			wantError: "not owned by the selected import account",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var reads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/assets/cached" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				reads.Add(1)
				w.WriteHeader(tt.status)
				fmt.Fprint(w, tt.body)
			}))
			defer server.Close()
			application := newTestApp(t, server.URL)
			application.Cfg.DedupMode = tt.mode
			owner := &importOwner{client: application.Client, id: "owner-1", scope: "scope"}
			application.State.Set("asset/scope/gp_fixture", "cached")
			// A blank media URL yields an immediate local error if repair
			// reaches the source download, with no request to Google.
			id, uploaded, _, _, err := application.processItem(context.Background(), application.Config(), owner,
				googlephotos.Photo{ID: "fixture"}, "Holiday", immich.NewAssetIndex())
			validErr := tt.wantError == "" && err == nil ||
				tt.wantError != "" && err != nil && strings.Contains(err.Error(), tt.wantError)
			if id != tt.wantID || uploaded || !validErr || reads.Load() != 1 {
				t.Fatalf("got id=%q uploaded=%t error=%v reads=%d; want id=%q error=%q and 1 lookup",
					id, uploaded, err, reads.Load(), tt.wantID, tt.wantError)
			}
		})
	}
}
