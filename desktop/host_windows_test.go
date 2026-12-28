//go:build windows

package main

import (
	"flag"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

var nativeAgent = flag.Bool("native-agent", false, "validate the synthetic Magpie workflow on a hidden native window")
var nativeWeb = flag.Bool("native-web", false, "include an untrusted static WebView2 fixture in the Windows smoke test")
var nativeHost = flag.Bool("native-host", false, "exercise a hidden Windows native doro window")

// The OS event loop must run on the main goroutine. Normal tests use
// ui.NewTester and need neither a desktop session nor a WebView runtime.
func TestMain(m *testing.M) {
	flag.Parse()
	if *nativeAgent {
		if err := smokeAgentHost(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	} else if *nativeHost || *nativeWeb {
		if err := smokeHost(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	os.Exit(m.Run())
}

func smokeHost() error {
	app, err := newWorkspace("doro", "")
	if err != nil {
		return err
	}
	defer app.close()
	var loaded atomic.Bool
	mygo.App.SetName("doro GUI smoke")
	mygo.App.WhenReady(func() {
		pane := ui.NewSignal[*mygo.WebView](nil)
		w := mygo.NewWindow(mygo.WindowOptions{Hidden: true, Title: "doro test", Width: 1100, Height: 680,
			Content: ui.View(func() {
				ui.Split(ui.NewSignal[float32](250), app.view, func() {
					ui.Dynamic(func() {
						if v := pane.Get(); v != nil {
							ui.WebView(v).Style(s.Width(s.Fill), s.Height(s.Fill))
						}
					})
				}).Second().Style(full)
			})})
		if !*nativeWeb {
			w.Update(func() { w.SetContentSize(840, 520); loaded.Store(true); w.Close() })
			return
		}
		v, e := w.NewWebView(mygo.WebViewOptions{Page: mygo.PageOptions{Untrusted: true}})
		if e != nil {
			fmt.Fprintln(os.Stderr, e)
			w.Close()
			return
		}
		pane.Set(v)
		v.Page().OnPageTitleUpdated(func(event *mygo.TitleEvent) {
			if event.Title != "doro-local-test" || !loaded.CompareAndSwap(false, true) {
				return
			}
			// Destroy the view and let WebView2 dispatch its final callbacks
			// while the parent still has a live message pump.
			w.Update(func() {
				w.SetContentSize(860, 600)
				pane.Set(nil)
				v.Destroy()
				time.AfterFunc(time.Second, w.Close)
			})
		})
		v.Page().LoadHTML("<!doctype html><meta http-equiv='Content-Security-Policy' content=\"default-src 'none'\"><title>doro-local-test</title><p>Static preview</p>", "")
	})
	var timedOut atomic.Bool
	deadline := time.AfterFunc(20*time.Second, func() { timedOut.Store(true); mygo.App.Quit() })
	defer deadline.Stop()
	if err := mygo.App.Run(); err != nil {
		return err
	}
	if timedOut.Load() {
		return fmt.Errorf("native host shutdown timed out")
	}
	if !loaded.Load() {
		return fmt.Errorf("WebView did not report the static fixture title")
	}
	fmt.Println("native fixture loaded")
	return nil
}
