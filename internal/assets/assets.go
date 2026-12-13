// Package assets loads the collector bundle and the Faro SDK files served
// under /__rum/.
package assets

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/maniack/rum-injector/internal/inject"
)

// Prefix is the URL path prefix owned by the injector on every host.
const Prefix = "/__rum/"

// File is one servable asset.
type File struct {
	Body         []byte
	Gzip         []byte // nil when compression does not help
	ContentType  string
	CacheControl string
}

// Set is the immutable set of assets.
type Set struct {
	// InlineJS is the mini collector escaped for embedding in <script>.
	InlineJS []byte
	files    map[string]*File // keyed by path below Prefix, e.g. "m.js"
}

const (
	miniName     = "m.js"
	cacheMini    = "public, max-age=3600"
	cacheVersion = "public, max-age=31536000, immutable"
)

// Load reads dir: m.js (the mini collector, required) and sdk/*.js
// (versioned Faro bundles, served as immutable).
func Load(dir string) (*Set, error) {
	mini, err := os.ReadFile(filepath.Join(dir, miniName))
	if err != nil {
		return nil, fmt.Errorf("mini collector: %w", err)
	}
	if len(bytes.TrimSpace(mini)) == 0 {
		return nil, fmt.Errorf("mini collector %s is empty", filepath.Join(dir, miniName))
	}
	s := &Set{InlineJS: inject.EscapeInlineJS(mini), files: map[string]*File{}}
	s.files[miniName] = newFile(mini, cacheMini)

	sdk, err := filepath.Glob(filepath.Join(dir, "sdk", "*.js"))
	if err != nil {
		return nil, err
	}
	for _, p := range sdk {
		b, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		s.files["sdk/"+filepath.Base(p)] = newFile(b, cacheVersion)
	}
	return s, nil
}

func newFile(b []byte, cache string) *File {
	f := &File{Body: b, ContentType: "application/javascript; charset=utf-8", CacheControl: cache}
	var z bytes.Buffer
	w, _ := gzip.NewWriterLevel(&z, gzip.BestCompression)
	_, _ = w.Write(b)
	_ = w.Close()
	if z.Len() < len(b) {
		f.Gzip = z.Bytes()
	}
	return f
}

// Lookup returns the asset for a request path (query string ignored).
func (s *Set) Lookup(path string) (*File, bool) {
	if i := strings.IndexByte(path, '?'); i >= 0 {
		path = path[:i]
	}
	f, ok := s.files[strings.TrimPrefix(path, Prefix)]
	return f, ok
}

// Names lists the servable paths, for logging.
func (s *Set) Names() []string {
	out := make([]string, 0, len(s.files))
	for k := range s.files {
		out = append(out, Prefix+k)
	}
	return out
}
