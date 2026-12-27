package session

import "github.com/klarkxy/doro/mode/internal/engine"

type BackgroundActivity = engine.BackgroundActivity

// BackgroundActivity reports registered work from completed turns of this
// physical VM. The snapshot is still available after Close.
func (s *Session) BackgroundActivity() BackgroundActivity {
	return s.rt.Loop().BackgroundActivity()
}
