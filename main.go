package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"warreth.dev/gphotos2immich/pkg/app"
	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/web"
)

func main() {
	// Redirect stdout and stderr to our log buffer
	r, w, _ := os.Pipe()
	os.Stdout = w
	os.Stderr = w
	log.SetOutput(w)

	go func() {
		buf := make([]byte, 1024)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				web.GlobalLogBuffer.Write(buf[:n])
			}
			if err != nil {
				break
			}
		}
	}()

	log.Println(">> gPhotos2Immich <<")

	disableWebUI := os.Getenv("DISABLE_WEBUI") == "true"
	port := 8080
	if portStr := os.Getenv("PORT"); portStr != "" {
		if p, err := strconv.Atoi(portStr); err == nil {
			port = p
		}
	}

	reloadCh := make(chan struct{}, 1)

	var (
		currentAppMu sync.RWMutex
		currentApp   *app.App
		stopCurrent  func()
	)

	var webUI *web.Server

	if !disableWebUI {
		// Start web UI in the background
		webUI = web.NewServer("config.json")
		webUI.OnConfigChange = func(cfg *config.Config) bool {
			currentAppMu.Lock()
			defer currentAppMu.Unlock()
			if cfg != nil && cfg.Validate() == nil && currentApp != nil &&
				!app.NeedsRestart(currentApp.Config(), cfg) {
				currentApp.UpdateConfig(cfg)
				log.Println("Configuration applied live.")
				return false
			}
			if stopCurrent != nil {
				stopCurrent()
				currentApp, stopCurrent = nil, nil
			}
			select {
			case reloadCh <- struct{}{}:
			default:
			}
			return true
		}
		webUI.OnSyncTrigger = func() {
			currentAppMu.RLock()
			appl := currentApp
			currentAppMu.RUnlock()

			if appl != nil {
				log.Println("Manual sync requested via API/Web UI.")
				appl.TriggerSync()
				return
			}

			// The app is not running yet (e.g. it is waiting for a
			// configuration update). Re-run the startup path so a manual
			// sync also works before the first successful connection.
			log.Println("Manual sync requested, reinitializing application...")
			select {
			case reloadCh <- struct{}{}:
			default:
			}
		}

		go func() {
			if err := webUI.Start(port); err != nil {
				log.Printf("Web server error: %v\n", err)
			}
		}()

		// Wait briefly to ensure UI server starts outputting its message
		time.Sleep(100 * time.Millisecond)
	}

	// Context with graceful shutdown on SIGINT/SIGTERM
	rootCtx, cancelRoot := context.WithCancel(context.Background())
	defer cancelRoot()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		sig := <-sigCh
		log.Printf("\nReceived %s, shutting down gracefully...\n", sig)
		cancelRoot()
	}()

	for {
		var cfg *config.Config
		var revision uint64
		var err error
		if webUI == nil {
			cfg, err = config.ReadConfig("config.json")
		} else {
			// A reload request queued before this read is covered by the
			// snapshot. Edits after the read invalidate its revision.
			select {
			case <-reloadCh:
			default:
			}
			cfg, revision, err = webUI.ReadConfig()
		}
		if err != nil || cfg.Validate() != nil {
			if err != nil {
				log.Printf("Warning: %v\n", err)
			} else {
				log.Printf("Invalid config: %v\n", cfg.Validate())
			}
			if !disableWebUI {
				log.Printf("Please verify configuration via the web UI at http://localhost:%d\n", port)
				log.Println("Waiting for configuration update...")

				select {
				case <-reloadCh:
					continue
				case <-rootCtx.Done():
					return
				}
			} else {
				log.Fatalf("Invalid configuration and Web UI is disabled. Exiting.")
			}
		}

		application, err := app.New(cfg)
		if err != nil {
			log.Printf("Error initializing app: %v\n", err)
			if !disableWebUI {
				log.Println("Waiting for configuration update...")
				select {
				case <-reloadCh:
					continue
				case <-rootCtx.Done():
					return
				}
			} else {
				log.Fatalf("Failed to initialize and Web UI is disabled. Exiting.")
			}
		}

		appCtx, cancelApp := context.WithCancel(rootCtx)
		stop := func() {
			cancelApp()
			application.PrivateImport.Close()
		}
		if webUI != nil && !webUI.AttachRuntime(revision, application.SyncBack, application.PrivateImport, func() {
			currentAppMu.Lock()
			defer currentAppMu.Unlock()
			currentApp, stopCurrent = application, stop
		}) {
			stop()
			continue
		}
		application.StartSyncBack(appCtx)

		// Run app in a goroutine
		appErrCh := make(chan error, 1)
		go func() {
			err := application.Run(appCtx)
			stop()
			currentAppMu.Lock()
			if currentApp == application {
				currentApp, stopCurrent = nil, nil
			}
			currentAppMu.Unlock()
			appErrCh <- err
		}()

		select {
		case <-reloadCh:
			log.Println("Reloading application...")
			cancelApp()
			<-appErrCh // Wait for current instance to shut down gracefully
		case err := <-appErrCh:
			if err != nil {
				log.Printf("Sync error: %v\n", err)
				if !disableWebUI {
					log.Println("Waiting for configuration update...")
					cancelApp()
					select {
					case <-reloadCh:
						continue
					case <-rootCtx.Done():
						return
					}
				} else {
					log.Fatalf("Fatal sync error with Web UI disabled. Exiting.")
				}
			} else {
				log.Println("Sync completed.")
				// Wait for next reload or context done
				select {
				case <-reloadCh:
				case <-rootCtx.Done():
					return
				}
			}
		case <-rootCtx.Done():
			cancelApp()
			<-appErrCh
			return
		}
	}
}
