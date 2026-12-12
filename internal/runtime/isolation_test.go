package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gokaykucuk/zymple/internal/appdef"
	"github.com/gokaykucuk/zymple/internal/execx"
	"github.com/gokaykucuk/zymple/internal/execx/execxtest"
)

func TestWriteReleaseWritesEnvFilesPrivately(t *testing.T) {
	d := &Docker{Runner: &execxtest.Fake{}, StateDir: t.TempDir()}
	dir := d.ReleaseDir("shop", 3)
	if dir != filepath.Join(d.StateDir, "apps", "shop", "releases", "3") {
		t.Fatalf("ReleaseDir = %s", dir)
	}
	r := &appdef.Rendered{Compose: []byte("name: x\n"), Files: map[string][]byte{"ocr.env": []byte("K=v\n")}}
	if err := d.WriteRelease("shop", 3, r); err != nil || !d.HasCompose("shop", 3) {
		t.Fatalf("WriteRelease: %v", err)
	}
	for _, name := range []string{"compose.yml", "ocr.env"} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("%s has mode %v, want 0600", name, info.Mode().Perm())
		}
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "ocr.env")); string(data) != "K=v\n" {
		t.Errorf("ocr.env = %q", data)
	}

	// Rendering the release again without the service's own env removes
	// the file with its secret.
	if err := d.WriteRelease("shop", 3, &appdef.Rendered{Compose: []byte("name: y\n")}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "ocr.env")); !os.IsNotExist(err) {
		t.Errorf("stale env file survived: %v", err)
	}

	for _, bad := range []string{"compose.yml", "../x.env", "sub/x.env", ".tmp-x"} {
		r := &appdef.Rendered{Compose: []byte("name: z\n"), Files: map[string][]byte{bad: []byte("K=v\n")}}
		if err := d.WriteRelease("shop", 4, r); err == nil {
			t.Errorf("file name %q was written", bad)
		}
	}
	if d.HasCompose("shop", 4) {
		t.Error("a refused release still got a compose file")
	}
}

func TestEnsureInternalNetwork(t *testing.T) {
	ctx := context.Background()
	fake := &execxtest.Fake{Handler: func(c execx.Cmd) (string, error) { return "true\n", nil }}
	d := &Docker{Runner: fake}
	if err := d.EnsureInternalNetwork(ctx, "shop"); err != nil || fake.Count("network create") != 0 {
		t.Fatalf("existing internal network: %v, %v", err, fake.Calls())
	}
	if got := fake.Find("network inspect"); !strings.HasSuffix(got, "{{.Internal}} zymple-shop-internal") {
		t.Errorf("inspected %q", got)
	}

	// A network of that name with a route out is refused, not used.
	fake.Handler = func(execx.Cmd) (string, error) { return "false\n", nil }
	if err := d.EnsureInternalNetwork(ctx, "shop"); err == nil || !strings.Contains(err.Error(), "not internal") {
		t.Fatalf("non-internal network: %v", err)
	}

	fake.Reset()
	fake.Handler = func(c execx.Cmd) (string, error) {
		if c.Args[1] == "inspect" {
			return "", errors.New("no such network")
		}
		return "", nil
	}
	if err := d.EnsureInternalNetwork(ctx, "shop"); err != nil {
		t.Fatal(err)
	}
	if got := fake.Find("network create"); got != "docker network create --internal --label zymple.app=shop zymple-shop-internal" {
		t.Errorf("created %q", got)
	}
}
