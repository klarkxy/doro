//go:build windows

package main

import (
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

// smokeAgentHost exercises the actual native event loop (including Post
// from the worker) with a hidden window. The same workflow with keyboard
// and mouse events lives in TestLocalMagpie, using ui.Tester.
func smokeAgentHost() error {
	model := os.Getenv("DORO_GUI_TEST_MAGPIE_MODEL")
	if model == "" {
		return fmt.Errorf("set DORO_GUI_TEST_MAGPIE_MODEL for the live native test")
	}
	dir, err := os.MkdirTemp("", "doro-test-project-")
	if err != nil {
		return err
	}
	defer os.Remove(dir)
	home, err := os.MkdirTemp("", "doro-test-settings-")
	if err != nil {
		return err
	}
	defer os.Remove(home)
	defer os.Remove(home + string(os.PathSeparator) + "test.json")
	app, err := testAgentWorkspace(dir, home, model, nil)
	if err != nil {
		return err
	}
	defer app.close()
	p := app.active()
	if p.model.Peek() != model {
		return fmt.Errorf("model not active")
	}
	var success atomic.Bool
	mygo.App.SetName("doro Agent integration")
	mygo.App.WhenReady(func() {
		w := mygo.NewWindow(mygo.WindowOptions{Hidden: true, Title: "doro Agent integration", Width: 1100, Height: 800, Content: ui.View(app.view)})
		state := 0
		// Use the UI thread for all signal reads and actions. Do not send
		// any project contents. A request must match the entire fixture.
		var tick func()
		tick = func() {
			if app.closed.Load() {
				return
			}
			switch state {
			case 0:
				p.toggleMode()
				p.draft.Set("const baseline = 30")
				app.submit(p)
				state++
			case 1:
				if p.run.Peek() == nil {
					p.toggleMode()
					p.draft.Set(liveQuestion)
					app.submit(p)
					state++
				}
			case 2:
				if v := p.waiting.Peek(); v != nil && v.confirm != nil {
					if strings.TrimSpace(v.confirm.Code) != fixtureCall || len(v.confirm.Inputs) != 0 {
						v.decide(false)
						w.Close()
						return
					}
					v.decide(true)
					state++
				} else if p.run.Peek() == nil {
					w.Close()
					return
				}
			case 3:
				if v := p.waiting.Peek(); v != nil && v.question != nil {
					if v.question.Request.Question != "delta" || !v.answer("12", false) {
						w.Close()
						return
					}
					state++
				} else if p.run.Peek() == nil {
					w.Close()
					return
				}
			case 4:
				if p.run.Peek() == nil {
					answered := false
					for _, r := range p.rows.Peek() {
						if r.live != nil && strings.Contains(r.live.Peek(), "42") {
							answered = true
						}
					}
					if !answered {
						w.Close()
						return
					}
					p.toggleMode()
					p.draft.Set("answer + 1")
					app.submit(p)
					state++
				}
			case 5:
				if p.run.Peek() == nil {
					for _, r := range p.rows.Peek() {
						if r.kind == "result" && r.text == "43" {
							success.Store(true)
						}
					}
					w.Close()
					return
				}
			}
			time.AfterFunc(50*time.Millisecond, func() { w.Update(tick) })
		}
		w.Update(tick)
	})
	timeout := time.AfterFunc(115*time.Second, func() { mygo.App.Quit() })
	defer timeout.Stop()
	if err := mygo.App.Run(); err != nil {
		return err
	}
	if !success.Load() {
		return fmt.Errorf("native model/JS flow did not finish")
	}
	fmt.Println("native Windows agent: 30 + 12 = 42, shared JS answer + 1 = 43")
	return nil
}
