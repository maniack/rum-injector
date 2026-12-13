package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestPolicy(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "c.yaml")
	if err := os.WriteFile(p, []byte("hosts:\n  My.example.com:\n    samplePercent: 25\n    fullFaro: false\n    excludePaths: [\"/remote.php/\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := LoadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	pol, err := NewPolicy("whoami.example.com, MY.example.com", true, 100, f)
	if err != nil {
		t.Fatal(err)
	}
	if !pol.Enabled("my.example.com") || !pol.Enabled("whoami.example.com") || pol.Enabled("kb.example.com") {
		t.Fatalf("canary list not applied")
	}
	if got, want := pol.For("my.example.com"), (Host{FullFaro: false, SamplePercent: 25, ExcludePaths: []string{"/remote.php/"}}); !reflect.DeepEqual(got, want) {
		t.Fatalf("For = %+v; want %+v", got, want)
	}
	if got := pol.For("whoami.example.com"); got.FullFaro != true || got.SamplePercent != 100 || got.ExcludePaths != nil {
		t.Fatalf("defaults not applied: %+v", got)
	}
	if !pol.For("my.example.com").Excluded("/remote.php/dav") || pol.For("my.example.com").Excluded("/apps") {
		t.Fatalf("Excluded wrong")
	}

	all, err := NewPolicy("*", true, 100, File{})
	if err != nil || !all.Enabled("anything.example") {
		t.Fatalf("* must enable all hosts: %v", err)
	}
}

func TestPolicyErrors(t *testing.T) {
	bad := 101
	cases := map[string]func() error{
		"no hosts":       func() error { _, err := NewPolicy(" , ", true, 100, File{}); return err },
		"sample default": func() error { _, err := NewPolicy("*", true, -1, File{}); return err },
		"sample override": func() error {
			_, err := NewPolicy("*", true, 100, File{Hosts: map[string]HostOverride{"a": {SamplePercent: &bad}}})
			return err
		},
		"exclude no slash": func() error {
			_, err := NewPolicy("*", true, 100, File{Hosts: map[string]HostOverride{"a": {ExcludePaths: []string{"x"}}}})
			return err
		},
	}
	for name, fn := range cases {
		if fn() == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "c.yaml")
	_ = os.WriteFile(p, []byte("hostz: {}\n"), 0o600)
	if _, err := LoadFile(p); err == nil {
		t.Errorf("unknown keys must be rejected")
	}
}
