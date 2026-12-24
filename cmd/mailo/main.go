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
	if err := run(); err != nil {
		if errors.Is(err, macos.ErrAlreadyRunning) {
			os.Exit(0)
		}
		log.Fatal(err)
	}
}

func run() error {
	cfgDir, err := store.ConfigDir()
	if err != nil {
		return err
	}

	single, err := macos.AcquireSingleInstance(cfgDir, nil)
	if err != nil {
		return err
	}
	defer single.Close()

	db, err := store.OpenDB(cfgDir)
	if err != nil {
		return err
	}
	defer db.Close()

	prefsStore := store.NewPrefsStore(cfgDir)
	secrets := store.NewEncryptedSecretStore(db, macos.NewKeychainStore(""))
	dialer := netx.NewDialer()

	app := ui.NewApp(prefsStore, db, secrets, dialer)
	if err := app.Setup(); err != nil {
		return err
	}
	single.SetOnActivate(app.ShowMainWindow)

	return mygo.App.Run()
}
