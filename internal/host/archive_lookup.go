package host

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
)

// LookupSessionID resolves just one ID without building a List of every
// archived history and snapshot in the workspace. Save publishes complete
// files atomically. Never hold the store lock for a whole scan or decode.
func (s *FileArchiveStore) LookupSessionID(ctx context.Context, namespace, id string) (SessionKey, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return SessionKey{}, false, err
	}
	if s.disabled || id == "" {
		return SessionKey{}, false, nil
	}
	ns := strings.TrimSpace(namespace)
	dir := filepath.Join(s.dir, scopeDirName(ns))
	files, err := s.readScopeEntries(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return SessionKey{}, false, nil
	}
	if err != nil {
		return SessionKey{}, false, err
	}
	var match SessionKey
	probe := newArchiveIDProbe(id)
	now := s.clock()
	for _, entry := range files {
		if err := ctx.Err(); err != nil {
			return SessionKey{}, false, err
		}
		if !entry.Type().IsRegular() || !isArchiveFileName(entry.Name()) {
			continue
		}
		raw, _, err := s.readArchiveFile(ctx, filepath.Join(dir, entry.Name()), probe)
		if err != nil && ctx.Err() != nil {
			return SessionKey{}, false, ctx.Err()
		}
		if len(raw) == 0 {
			continue
		}
		var env diskArchiveEnvelope
		if json.Unmarshal(raw, &env) != nil || env.Version != ArchiveSchemaVersion ||
			!archiveBoundaryMatches(ns, env.BoundaryVersion) ||
			env.Session.SessionID != id || s.isExpired(env.Session.Archive.ArchivedAt, now) {
			continue
		}
		key := env.Session.Key.Normalize()
		if key.Namespace != ns || key.Validate() != nil || sessionFileName(key.Name) != entry.Name() {
			continue
		}
		if match.Name == "" || key.Name < match.Name {
			match = key
		}
	}
	return match, match.Name != "", nil
}

// An envelope can contain repeated or case-folded keys. Only skip decoding
// if the requested ID is absent from the entire file. Plain ASCII session
// IDs can appear literally or via a JSON Unicode escape. Other IDs and all
// possible matches use the same full validation as Load.
type archiveIDProbe struct {
	id  []byte
	buf []byte
}

func newArchiveIDProbe(id string) *archiveIDProbe {
	if len(id) == 0 || len(id) > 1024 {
		return nil
	}
	for _, c := range id {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' && c != '_' {
			return nil
		}
	}
	return &archiveIDProbe{id: []byte(id), buf: make([]byte, 32<<10)}
}

func (p *archiveIDProbe) possible(ctx context.Context, r io.Reader) (bool, error) {
	overlap := max(1, len(p.id)-1)
	kept := 0
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		n, err := r.Read(p.buf[kept:])
		part := p.buf[:kept+n]
		if bytes.Contains(part, p.id) || bytes.Contains(part, []byte(`\u`)) {
			return true, nil
		}
		if err == io.EOF {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		kept = copy(p.buf, part[max(0, len(part)-overlap):])
	}
}
