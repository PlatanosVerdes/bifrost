// bifrost reads an AceStream channel list published on IPFS, writes Jellyfin's playlist and guide, and
// serves the proxy Jellyfin plays channels from. See README.md.
package main

import (
	"context"
	"log"
	"math/rand"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/PlatanosVerdes/bifrost/internal/access"
	"github.com/PlatanosVerdes/bifrost/internal/acelive"
	"github.com/PlatanosVerdes/bifrost/internal/catalog"
	"github.com/PlatanosVerdes/bifrost/internal/config"
	"github.com/PlatanosVerdes/bifrost/internal/env"
	"github.com/PlatanosVerdes/bifrost/internal/onair"
	"github.com/PlatanosVerdes/bifrost/internal/slate"
	"github.com/PlatanosVerdes/bifrost/internal/stream"
	"github.com/PlatanosVerdes/bifrost/internal/web"
)

var buildVersion = "local"

func main() {
	cfg := loadConfig()
	settings, err := config.Watch(cfg.configFile)
	if err != nil {
		log.Fatalf("Config: %v", err)
	}
	go settings.Poll(context.Background(), 5*time.Second)
	cat := &catalog.Catalog{Settings: settings.Current}
	sched := &catalog.Schedule{}
	board := &catalog.Board{}

	ffmpeg := findFFmpeg(env.Get("FFMPEG", "ffmpeg"))
	var offAir, loading *slate.Slate
	if ffmpeg != "" {
		if offAir, err = slate.New(slate.OffAir); err != nil {
			log.Fatalf("the embedded slate: %v", err)
		}
		if loading, err = slate.New(slate.Loading); err != nil {
			log.Fatalf("the embedded loading slate: %v", err)
		}
	}
	air := onair.New(onair.Config{
		Engine:   cfg.aceserveBaseURL,
		File:     filepath.Join(cfg.list.StateDir, "infohashes.json"),
		Settings: settings.Current,
		Channels: cat.Names,
	})
	go air.Run(context.Background())
	live := acelive.New(acelive.Config{File: filepath.Join(cfg.list.StateDir, "content-ids.json")})
	h := stream.NewHub(stream.Config{
		Engine:      cfg.aceserveBaseURL,
		JellyfinURL: cfg.list.JellyfinURL,
		JellyfinKey: cfg.list.JellyfinAPIKey,
		FFmpeg:      ffmpeg,
		ThumbsDir:   filepath.Join(cfg.list.StateDir, "thumbs"),
		Slate:       offAir,
		Loading:     loading,
		Catalog:     cat,
		Schedule:    sched,
		Settings:    settings.Current,
		OnAir:       air.Status,
		Listed:      live.Listed,
	})
	cat.Blocked = catalog.LoadBlocklist(cfg.list.StateDir)
	factsFile := filepath.Join(cfg.list.StateDir, "sources.json")
	h.LoadFacts(factsFile)
	go h.KeepFacts(factsFile, 30*time.Second)
	go h.RetestHidden()

	if cfg.list.JellyfinURL != "" {
		go h.CloseOrphans(time.Minute)
	}

	// The guide left by the last run, so the page knows what airs before the first pass cuts a new one.
	_ = sched.Load(filepath.Join(filepath.Dir(cfg.list.OutputFile), "guide.xml"))

	if cfg.list.PushgatewayURL != "" {
		go h.PushSwarm(cfg.list.PushgatewayURL)
	}

	l := &catalog.Lister{Config: cfg.list, Catalog: cat, Schedule: sched, Status: board, Failed: h.Failed, Watching: h.Active}
	go func() {
		for {
			l.Run()
			sleep := catalog.SleepMin + rand.Intn(catalog.SleepRange)
			log.Printf("Sleeping %dm%ds...", sleep/60, sleep%60)
			time.Sleep(time.Duration(sleep) * time.Second)
		}
	}()

	log.Printf("bifrost %s: %s -> %s, playlist %s", buildVersion, cfg.listenAddr, cfg.aceserveBaseURL, cfg.list.OutputFile)
	// No WriteTimeout: a stream answer lasts as long as the broadcast.
	a := &web.API{Name: env.Get("BIFROST_NAME", hostname()), Version: buildVersion, Hub: h, Catalog: cat, List: board, Config: settings, OnAir: air}
	srv := &http.Server{Addr: cfg.listenAddr, Handler: web.Routes(a, access.New(cfg.access)), ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(srv.ListenAndServe())
}

func findFFmpeg(name string) string {
	if name == "off" {
		return ""
	}
	path, err := exec.LookPath(name)
	if err != nil {
		log.Printf("[proxy] no ffmpeg (%v): sources are relayed raw, and a switch may freeze some players", err)
		return ""
	}
	return path
}

func hostname() string {
	if h, err := os.Hostname(); err == nil {
		return h
	}
	return "bifrost"
}

type settings struct {
	configFile      string
	listenAddr      string
	aceserveBaseURL string
	list            catalog.Config
	access          access.Config
}

func loadConfig() settings {
	// A path is a file of lists, reread on every pass so an edit needs no restart.
	raw, file := env.Must("SOURCE_URLS"), ""
	var lists [][]string
	var err error
	if strings.HasPrefix(raw, "/") {
		file = raw
		lists, err = catalog.ReadSourceFile(file)
	} else {
		lists, err = catalog.ParseSourceLists(raw)
	}
	if err != nil {
		log.Fatalf("SOURCE_URLS: %v", err)
	}
	stateDir := env.Get("STATE_DIR", "/state")
	return settings{
		configFile:      env.Get("CONFIG_FILE", "/config/bifrost.yml"),
		listenAddr:      env.Get("LISTEN_ADDR", ":6879"),
		aceserveBaseURL: env.Get("ACESERVE_BASE_URL", "http://aceserve:6878"),
		list: catalog.Config{
			OutputFile:     env.Get("OUTPUT_FILE", "/data/channels_ace.m3u"),
			StateDir:       stateDir,
			ChannelBaseURL: env.Get("CHANNEL_BASE_URL", "http://bifrost:6879/channel/"),
			GuideSourceURL: os.Getenv("GUIDE_SOURCE_URL"),
			SourceLists:    lists,
			SourceFile:     file,
			PushgatewayURL: os.Getenv("PUSHGATEWAY_URL"),
			JellyfinURL:    env.Must("JELLYFIN_URL"),
			JellyfinAPIKey: env.Must("JELLYFIN_API_KEY"),
		},
		access: access.Config{
			StateDir:   stateDir,
			Admins:     os.Getenv("BIFROST_ADMINS"),
			TeamDomain: os.Getenv("ACCESS_TEAM_DOMAIN"),
			AUD:        os.Getenv("ACCESS_AUD"),
			JoinAUD:    os.Getenv("ACCESS_JOIN_AUD"),
			AccountID:  os.Getenv("CLOUDFLARE_ACCOUNT_ID"),
			APIToken:   os.Getenv("CLOUDFLARE_API_TOKEN"),
		},
	}
}
