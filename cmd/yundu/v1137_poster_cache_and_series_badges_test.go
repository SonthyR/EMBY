package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestV1137CustomEmbyPosterPathEligibilityAndSecurity(t *testing.T) {
	accepted := []string{
		"/img/i/primary/01M7CGHD414X8YM316R7HCZHQ8",
		"/img/i/fanart/01MAZ3YCRYR7YJ7HFNRPFSHTFK",
		"/img/i/logo/01MAZ3YCRYR7YJ7HFNRPFSHTFK",
		"/img/c/common/01M2J2NQXX103S7KHACENNWN15",
		"/emby/img/i/primary/01M7CGHD414X8YM316R7HCZHQ8",
	}
	for _, p := range accepted {
		if !isCustomEmbyPosterPath(p) {
			t.Fatalf("expected custom poster path %q to be accepted", p)
		}
		u, err := url.Parse(p)
		if err != nil {
			t.Fatalf("parse %q: %v", p, err)
		}
		if _, ok := normalizeEmbyImageCachePath(u); !ok {
			t.Fatalf("expected normalizeEmbyImageCachePath(%q) to succeed", p)
		}
	}

	rejected := []string{
		"/img/u/avatar/01M7CGHD414X8YM316R7HCZHQ8",
		"/img/i/primary/short",
		"/img/i/evil/01M7CGHD414X8YM316R7HCZHQ8",
		"/img/i/primary/../secret",
		"/img/i/primary/01M7%2Fevil",
		"/img/i/primary/01M7%5Cevil",
		"/emby/img/u/primary/01M7CGHD414X8YM316R7HCZHQ8",
		"/foo/img/i/primary/01M7CGHD414X8YM316R7HCZHQ8",
	}
	for _, p := range rejected {
		if isCustomEmbyPosterPath(p) {
			t.Fatalf("expected path %q to be rejected", p)
		}
	}
}

func TestV1137AssetCacheCustomPosterCrossUserShareAndSingleFlight(t *testing.T) {
	app := newTestApp(t)
	cache := newAssetCache(t.TempDir())
	app.pm.SetAssetCache(cache)

	var originHits atomic.Int32
	posterBytes := []byte("fake-jpeg-poster-payload-0123456789")
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originHits.Add(1)
		time.Sleep(80 * time.Millisecond)
		w.Header().Set("Content-Type", "image/jpeg")
		// Intentionally omit literal "public" directive to prove custom immutable
		// poster paths share across users cleanly.
		w.Header().Set("Cache-Control", "max-age=86400")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(posterBytes)
	}))
	defer origin.Close()

	// Use legacy saved rules WITHOUT /img/i/* to verify automatic eligibility.
	site, err := app.db.CreateSiteRecord(Site{
		Name:               "PosterSite",
		IngressMode:        ingressModePath,
		PathPrefix:         "/poster",
		TargetURL:          origin.URL,
		UAMode:             passthroughUAMode,
		Enabled:            true,
		AssetCacheEnabled:  true,
		AssetCacheTTLSec:   3600,
		AssetCacheMaxBytes: 16 << 20,
		AssetCacheRules:    "*/file/*\n*/emby/Items/*/Images/*",
	}, SiteAccountInput{AccountName: "shared", Username: "shared", Password: "secret"})
	if err != nil {
		t.Fatalf("CreateSiteRecord: %v", err)
	}
	if err := app.pm.StartSite(*site); err != nil {
		t.Fatalf("StartSite: %v", err)
	}
	handler, ok := app.pm.SiteHandler(site.ID)
	if !ok {
		t.Fatalf("missing site handler")
	}

	posterPath := "/img/i/primary/01M7CGHD414X8YM316R7HCZHQ8"
	const workers = 4
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			token := "user-a"
			if idx%2 == 1 {
				token = "user-b"
			}
			req := httptest.NewRequest(http.MethodGet, posterPath, nil)
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				errs <- fmt.Errorf("worker %d status=%d body=%s", idx, rec.Code, rec.Body.String())
				return
			}
			if rec.Body.String() != string(posterBytes) {
				errs <- fmt.Errorf("worker %d body mismatch: got %q", idx, rec.Body.String())
				return
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if hits := originHits.Load(); hits != 1 {
		t.Fatalf("expected SingleFlight to coalesce 4 concurrent requests into 1 upstream hit, got %d", hits)
	}

	// Follow-up request from a 3rd user MUST hit the shared disk cache.
	reqC := httptest.NewRequest(http.MethodGet, posterPath, nil)
	reqC.Header.Set("Authorization", "Bearer user-c")
	recC := httptest.NewRecorder()
	handler.ServeHTTP(recC, reqC)
	if recC.Code != http.StatusOK || recC.Body.String() != string(posterBytes) {
		t.Fatalf("user-c failed: status=%d body=%q", recC.Code, recC.Body.String())
	}
	if got := recC.Header().Get("X-Meridian-Cache"); got != "HIT" {
		t.Fatalf("expected user-c X-Meridian-Cache=HIT, got %q", got)
	}
	if hits := originHits.Load(); hits != 1 {
		t.Fatalf("expected upstream hits to remain 1 after shared cache HIT, got %d", hits)
	}
}

func TestV1137InMemoryImageCacheCustomPosterAndSharedTaggedHit(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	target := imageCacheTestTarget(t, "https://media.example")

	// 1. Custom poster path shares RAM cache across different users even without literal "public".
	site := newImageCacheTestSite(&now, imageCacheMaxProcessBytes, imageCacheMaxSiteBytes, 1)
	var customHits int
	customNext := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		customHits++
		w.Header().Set("Content-Type", "image/webp")
		w.Header().Set("Cache-Control", "max-age=3600")
		_, _ = w.Write([]byte("custom-poster-bytes"))
	})
	hA := http.Header{"X-Emby-Token": {"tok-a"}}
	hB := http.Header{"X-Emby-Token": {"tok-b"}}
	r1 := imageCacheTestRequest(site, target, customNext, http.MethodGet, "/img/i/primary/01M7CGHD414X8YM316R7HCZHQ8", hA)
	r2 := imageCacheTestRequest(site, target, customNext, http.MethodGet, "/img/i/primary/01M7CGHD414X8YM316R7HCZHQ8", hB)
	if r1.Code != http.StatusOK || r2.Code != http.StatusOK || r2.Body.String() != "custom-poster-bytes" {
		t.Fatalf("unexpected custom poster responses: r1=%d r2=%d body=%q", r1.Code, r2.Code, r2.Body.String())
	}
	if customHits != 1 {
		t.Fatalf("expected custom poster RAM cache shared across users (1 hit), got %d", customHits)
	}

	// 2. Tagged Emby image WITH Cache-Control: public shares across users.
	var pubHits int
	pubNext := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		pubHits++
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		_, _ = w.Write([]byte("public-tagged-bytes"))
	})
	_ = imageCacheTestRequest(site, target, pubNext, http.MethodGet, "/Items/42/Images/Primary?tag=abc123", hA)
	rPub2 := imageCacheTestRequest(site, target, pubNext, http.MethodGet, "/Items/42/Images/Primary?tag=abc123", hB)
	if pubHits != 1 || rPub2.Body.String() != "public-tagged-bytes" {
		t.Fatalf("expected public tagged image shared across users (1 hit), got %d body=%q", pubHits, rPub2.Body.String())
	}

	// 3. Tagged Emby image WITHOUT Cache-Control: public MUST stay isolated per user.
	var privHits int
	privNext := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		privHits++
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Cache-Control", "max-age=3600")
		_, _ = w.Write([]byte("private-tagged-bytes"))
	})
	_ = imageCacheTestRequest(site, target, privNext, http.MethodGet, "/Items/43/Images/Primary?tag=def456", hA)
	_ = imageCacheTestRequest(site, target, privNext, http.MethodGet, "/Items/43/Images/Primary?tag=def456", hB)
	if privHits != 2 {
		t.Fatalf("expected non-public tagged image isolated per user (2 hits), got %d", privHits)
	}
}

func TestV1137SeriesAndSeasonPersonalUnplayedBadgesCrossServer(t *testing.T) {
	app := newTestApp(t)
	db := app.db

	siteA, err := db.CreateSiteRecord(Site{
		Name: "SiteA", ListenPort: 19201, IngressMode: ingressModePath, PathPrefix: "/a",
		TargetURL: "http://127.0.0.1:1", UAMode: passthroughUAMode, Enabled: true,
	}, SiteAccountInput{AccountName: "sharedA", Username: "sharedA", Password: "secret"})
	if err != nil {
		t.Fatalf("CreateSiteRecord A: %v", err)
	}
	siteB, err := db.CreateSiteRecord(Site{
		Name: "SiteB", ListenPort: 19202, IngressMode: ingressModePath, PathPrefix: "/b",
		TargetURL: "http://127.0.0.1:1", UAMode: passthroughUAMode, Enabled: true,
	}, SiteAccountInput{AccountName: "sharedB", Username: "sharedB", Password: "secret"})
	if err != nil {
		t.Fatalf("CreateSiteRecord B: %v", err)
	}

	boolPtr := func(v bool) *bool { return &v }
	uid, err := app.saveShareUser(0, ShareUserInput{
		Username: "watcher", Password: "pass1234", Enabled: boolPtr(true),
		IsolateWatchHistory: boolPtr(true),
		Sites:               []ShareUserSiteInput{{SiteID: siteA.ID}, {SiteID: siteB.ID}},
	})
	if err != nil {
		t.Fatalf("saveShareUser watcher: %v", err)
	}
	freshUID, err := app.saveShareUser(0, ShareUserInput{
		Username: "fresh", Password: "pass1234", Enabled: boolPtr(true),
		IsolateWatchHistory: boolPtr(true),
		Sites:               []ShareUserSiteInput{{SiteID: siteB.ID}},
	})
	if err != nil {
		t.Fatalf("saveShareUser fresh: %v", err)
	}

	seedEpisode := func(itemID string, season, ep int, played bool, posTicks int64, offset time.Duration) {
		t.Helper()
		ts := time.Now().Add(offset).UnixMilli()
		if _, _, err := db.upsertShareWatchHistoryProgress(watchProgressUpsert{
			ShareUserID: uid, SiteID: siteA.ID, SiteName: siteA.Name,
			ItemID: itemID, PositionTicks: posTicks, HasPosition: true, LastPlayedAtMS: ts,
		}); err != nil {
			t.Fatalf("upsert %s: %v", itemID, err)
		}
		if played {
			if _, err := db.setShareWatchHistoryPlayed(uid, siteA.ID, siteA.Name, itemID, true, ts); err != nil {
				t.Fatalf("played %s: %v", itemID, err)
			}
		}
		if _, err := db.enrichShareWatchHistoryMetadata(uid, siteA.ID, siteA.Name, itemID, playbackItemMetadata{
			itemType:      "Episode",
			itemName:      fmt.Sprintf("E%02d", ep),
			seriesID:      "ser-a",
			seriesName:    "三体",
			seriesTmdbID:  "126725",
			seasonNumber:  season,
			episodeNumber: ep,
		}); err != nil {
			t.Fatalf("enrich %s: %v", itemID, err)
		}
	}

	// User watched 2 of 4 episodes (E1 & E2 played, E3 in progress).
	seedEpisode("ep-1", 1, 1, true, 0, -3*time.Minute)
	seedEpisode("ep-2", 1, 2, true, 0, -2*time.Minute)
	seedEpisode("ep-3", 1, 3, false, 600*embyTicksPerSecond, -1*time.Minute)

	watchIdx, err := db.loadUserWatchIndexForSite(uid, siteB.ID)
	if err != nil {
		t.Fatalf("loadUserWatchIndexForSite watcher: %v", err)
	}
	freshIdx, err := db.loadUserWatchIndexForSite(freshUID, siteB.ID)
	if err != nil {
		t.Fatalf("loadUserWatchIndexForSite fresh: %v", err)
	}
	emptyFavs := &userFavoritesIndex{byMediaKey: map[string]ShareFavoriteItem{}}

	// 1. Series on Site B with RecursiveItemCount=4 (master account already watched 4/4).
	serItem := map[string]any{
		"Id":                 "ser-b",
		"Type":               "Series",
		"Name":               "三体",
		"RecursiveItemCount": float64(4),
		"ProviderIds":        map[string]any{"Tmdb": "126725"},
		"UserData": map[string]any{
			"Played":            true,
			"UnplayedItemCount": float64(0),
			"PlayedPercentage":  float64(100),
		},
	}
	changed, mapEntries := applyIsolatedUserDataToItem(serItem, watchIdx, emptyFavs)
	if !changed {
		t.Fatalf("expected Series UserData rewrite")
	}
	ud := serItem["UserData"].(map[string]any)
	if got := jsonIntField(ud["UnplayedItemCount"]); got != 2 {
		t.Fatalf("expected UnplayedItemCount=2, got %d", got)
	}
	if ud["Played"] != false {
		t.Fatalf("expected Played=false, got %v", ud["Played"])
	}
	if pct := jsonFloatField(ud["PlayedPercentage"]); pct != 50 {
		t.Fatalf("expected PlayedPercentage=50, got %v", pct)
	}
	if lastDate, _ := ud["LastPlayedDate"].(string); lastDate == "" {
		t.Fatalf("expected LastPlayedDate populated")
	}
	if len(mapEntries) != 1 || mapEntries[0].MediaKey != "series:tmdb:126725" || mapEntries[0].ItemID != "ser-b" {
		t.Fatalf("expected opportunistic series mapping, got %+v", mapEntries)
	}

	// 2. Series on Site B WITHOUT RecursiveItemCount (inferred from master's 1 unplayed / 75% played = 4 total).
	serInferred := map[string]any{
		"Id":          "ser-b-2",
		"Type":        "Series",
		"Name":        "三体",
		"ProviderIds": map[string]any{"Tmdb": "126725"},
		"UserData": map[string]any{
			"Played":            false,
			"UnplayedItemCount": float64(1),
			"PlayedPercentage":  float64(75),
		},
	}
	applyIsolatedUserDataToItem(serInferred, watchIdx, emptyFavs)
	udInf := serInferred["UserData"].(map[string]any)
	if got := jsonIntField(udInf["UnplayedItemCount"]); got != 2 {
		t.Fatalf("expected inferred UnplayedItemCount=2, got %d", got)
	}

	// 3. Brand-new user MUST see UnplayedItemCount=4 and Played=false (no master leak).
	serFresh := map[string]any{
		"Id":                 "ser-b",
		"Type":               "Series",
		"Name":               "三体",
		"RecursiveItemCount": float64(4),
		"ProviderIds":        map[string]any{"Tmdb": "126725"},
		"UserData": map[string]any{
			"Played":            true,
			"UnplayedItemCount": float64(0),
			"PlayedPercentage":  float64(100),
		},
	}
	applyIsolatedUserDataToItem(serFresh, freshIdx, emptyFavs)
	udFresh := serFresh["UserData"].(map[string]any)
	if got := jsonIntField(udFresh["UnplayedItemCount"]); got != 4 || udFresh["Played"] != false {
		t.Fatalf("expected fresh user UnplayedItemCount=4 Played=false, got %+v", udFresh)
	}

	// 4. Series with ONLY ChildCount=2 (seasons, NOT episodes) must NOT misuse ChildCount.
	serSeasonsOnly := map[string]any{
		"Id":          "ser-b-seasons",
		"Type":        "Series",
		"Name":        "三体",
		"ChildCount":  float64(2),
		"ProviderIds": map[string]any{"Tmdb": "126725"},
		"UserData": map[string]any{
			"Played":            true,
			"UnplayedItemCount": float64(0),
		},
	}
	applyIsolatedUserDataToItem(serSeasonsOnly, watchIdx, emptyFavs)
	udSO := serSeasonsOnly["UserData"].(map[string]any)
	if _, exists := udSO["UnplayedItemCount"]; exists {
		t.Fatalf("Series with only ChildCount=2 must not misuse season count as episode count: %+v", udSO)
	}
	if udSO["Played"] != false {
		t.Fatalf("expected Played=false when episode count unknown, got %+v", udSO)
	}

	// 5. Season item with IndexNumber=1 and ChildCount=4 reports personal 2 unplayed (50%).
	seasonItem := map[string]any{
		"Id":          "season-b-1",
		"Type":        "Season",
		"SeriesId":    "ser-b",
		"SeriesName":  "三体",
		"IndexNumber": float64(1),
		"ChildCount":  float64(4),
		"UserData": map[string]any{
			"Played":            true,
			"UnplayedItemCount": float64(0),
		},
	}
	applyIsolatedUserDataToItem(seasonItem, watchIdx, emptyFavs)
	udSeason := seasonItem["UserData"].(map[string]any)
	if got := jsonIntField(udSeason["UnplayedItemCount"]); got != 2 || udSeason["Played"] != false || jsonFloatField(udSeason["PlayedPercentage"]) != 50 {
		t.Fatalf("expected Season UnplayedItemCount=2 Played=false Pct=50, got %+v", udSeason)
	}

	// 6. Mark remaining 2 episodes played -> both Series and Season become Played=true, UnplayedItemCount=0, Pct=100.
	seedEpisode("ep-3", 1, 3, true, 0, 10*time.Second)
	seedEpisode("ep-4", 1, 4, true, 0, 20*time.Second)
	watchIdxDone, err := db.loadUserWatchIndexForSite(uid, siteB.ID)
	if err != nil {
		t.Fatalf("reload watchIdx: %v", err)
	}
	applyIsolatedUserDataToItem(serItem, watchIdxDone, emptyFavs)
	udDone := serItem["UserData"].(map[string]any)
	if got := jsonIntField(udDone["UnplayedItemCount"]); got != 0 || udDone["Played"] != true || jsonFloatField(udDone["PlayedPercentage"]) != 100 {
		t.Fatalf("expected completed Series UnplayedItemCount=0 Played=true Pct=100, got %+v", udDone)
	}
	applyIsolatedUserDataToItem(seasonItem, watchIdxDone, emptyFavs)
	udSeasonDone := seasonItem["UserData"].(map[string]any)
	if got := jsonIntField(udSeasonDone["UnplayedItemCount"]); got != 0 || udSeasonDone["Played"] != true || jsonFloatField(udSeasonDone["PlayedPercentage"]) != 100 {
		t.Fatalf("expected completed Season UnplayedItemCount=0 Played=true Pct=100, got %+v", udSeasonDone)
	}
}
