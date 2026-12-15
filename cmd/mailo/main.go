package main

import (
	"errors"
	"log"
	"os"

	"github.com/egoist/mygo"
	"mailo/internal/netx"
	"mailo/internal/platform/macos"
	"mailo/internal/store"
	"mailo/internal/ui"
)

func main() {
	cfgDir, err := store.ConfigDir()
	if err != nil {
		log.Fatalf("resolve config directory: %v", err)
	}

	single, err := macos.AcquireSingleInstance(cfgDir, nil)
	if err != nil {
		if errors.Is(err, macos.ErrAlreadyRunning) {
			os.Exit(0)
		}
		log.Fatalf("single instance lock: %v", err)
	}
	defer single.Close()

	db, err := store.OpenDB(cfgDir)
	if err != nil {
		log.Fatalf("open sqlite db: %v", err)
	}
	defer db.Close()

	prefsStore := store.NewPrefsStore(cfgDir)
	secrets := store.NewEncryptedSecretStore(db, macos.NewKeychainStore(""))
	dialer := netx.NewDialer()

	app := ui.NewApp(prefsStore, db, secrets, dialer)
	if err := app.Setup(); err != nil {
		log.Fatalf("setup app: %v", err)
	}
	single.SetOnActivate(app.ShowMainWindow)

	if err := mygo.App.Run(); err != nil {
		log.Fatalf("run mailo: %v", err)
	}
}
