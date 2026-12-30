package main

import (
	"log"
	"os"
	"path/filepath"

	"github.com/ELY-Open-Source/CrychicUI/sound"
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

func main() {
	dir, err := os.Getwd()
	if err != nil {
		log.Fatal(err)
	}
	var layoutPath string
	if base, err := os.UserConfigDir(); err == nil {
		layoutPath = filepath.Join(base, "doro", "layout.json")
	}
	sound.SetEnabled(false)
	mygo.App.WhenReady(func() {
		app, err := workspaceWithStartupArgs(dir, layoutPath, configured(nil), os.Args[1:])
		if err != nil {
			log.Fatal(err)
		}
		app.autoOfferOnboarding = true
		w := mygo.NewWindow(mygo.WindowOptions{
			Title: "doro", Width: 1160, Height: 780, MinWidth: 480, MinHeight: 360, StateKey: "doro-desktop",
			Content: ui.View(app.view),
		})
		w.OnClosed(app.close)
	})
	if err := mygo.App.Run(); err != nil {
		log.Fatal(err)
	}
}
