package deploy

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/gokaykucuk/zymple/internal/appdef"
)

// isolatedApp is an app whose ocr service gets one variable and no egress.
// Its env file holds the variable and a secret ocr must not see.
func isolatedApp(t *testing.T, env string) *appdef.App {
	t.Helper()
	app, err := appdef.Parse(
		[]byte("name: shop\ndomains: [shop.example.com]\nweb: { service: web, port: 3000 }\nrelease: [\"bin/migrate\"]\n"+
			"services:\n  ocr: { env: [OCR_KEY], network: internal }\n"),
		[]byte("services:\n  web:\n    image: ${IMAGE}\n  ocr:\n    image: ${IMAGE}\n"))
	if err != nil {
		t.Fatal(err)
	}
	app.Dir = t.TempDir()
	if env != "" {
		if err := os.WriteFile(filepath.Join(app.Dir, "env"), []byte(env), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return app
}

func wantOCREnv(t *testing.T, w *world, release int, want string) {
	t.Helper()
	r := w.rendered[release]
	if r == nil {
		t.Fatalf("release %d was not rendered", release)
	}
	if got := string(r.Files["ocr.env"]); got != want {
		t.Errorf("release %d: ocr.env = %q, want %q", release, got, want)
	}
	path := "/state/apps/shop/releases/" + strconv.Itoa(release) + "/ocr.env"
	if !strings.Contains(string(r.Compose), "path: "+path) {
		t.Errorf("release %d: compose does not point ocr at %s:\n%s", release, path, r.Compose)
	}
}

func TestDeployIsolatedService(t *testing.T) {
	w := newWorld()
	e := newEngine(t, w)
	app := isolatedApp(t, "OCR_KEY=k1\nSECRET=s\n")
	if _, err := e.Deploy(ctx, app, digestA, "ci", nil); err != nil {
		t.Fatal(err)
	}
	want := "ImageExists Acquire EnsureNetwork EnsureInternalNetwork Env WriteRelease RunRelease StartWeb Health Switch UpServices Pin Tags"
	if got := w.order(); got != want {
		t.Errorf("operation order:\n got %s\nwant %s", got, want)
	}
	wantOCREnv(t, w, 1, "OCR_KEY=k1\n")

	// A rollback renders from the current definition and env file, the same
	// way a deploy does, so the isolated service gets its file again.
	mustDeployApp(t, e, app, digestB)
	if err := os.WriteFile(filepath.Join(app.Dir, "env"), []byte("OCR_KEY=k2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w.resetLog()
	rel, err := e.Rollback(ctx, app, 0, "admin", nil)
	if err != nil {
		t.Fatal(err)
	}
	if rel.Number != 3 || !w.has("EnsureInternalNetwork") {
		t.Errorf("rollback = %+v, log %v", rel, w.log)
	}
	wantOCREnv(t, w, 3, "OCR_KEY=k2\n")

	// Reconcile re-renders a current release whose files are gone.
	delete(w.compose, 3)
	delete(w.webs, 3)
	w.resetLog()
	if err := e.Reconcile(ctx, app); err != nil {
		t.Fatal(err)
	}
	if !w.has("EnsureInternalNetwork") || !w.has("WriteRelease 3") {
		t.Errorf("reconcile log = %v", w.log)
	}
	wantOCREnv(t, w, 3, "OCR_KEY=k2\n")
}

func mustDeployApp(t *testing.T, e *Engine, app *appdef.App, digest string) {
	t.Helper()
	if _, err := e.Deploy(ctx, app, digest, "ci", nil); err != nil {
		t.Fatal(err)
	}
}

func TestDeployWithoutAListedVariableFails(t *testing.T) {
	for name, env := range map[string]string{"no env file": "", "variable absent": "SECRET=s\n"} {
		t.Run(name, func(t *testing.T) {
			w := newWorld()
			e := newEngine(t, w)
			_, err := e.Deploy(ctx, isolatedApp(t, env), digestA, "ci", nil)
			if err == nil || !strings.Contains(err.Error(), "start: service ocr: env OCR_KEY is not set in the app's env file") {
				t.Fatalf("err = %v", err)
			}
			if w.calls("WriteRelease") != 0 || w.calls("StartWeb") != 0 || w.calls("RunRelease") != 0 {
				t.Errorf("a deploy that cannot render went on: %v", w.log)
			}
			if !w.wasReleased(20001) {
				t.Error("the port of the failed attempt was kept")
			}
		})
	}
}

func TestInternalNetworkFailureFailsTheDeploy(t *testing.T) {
	w := newWorld()
	e := newEngine(t, w)
	w.fail["EnsureInternalNetwork"] = errInjected
	_, err := e.Deploy(ctx, isolatedApp(t, "OCR_KEY=k\n"), digestA, "ci", nil)
	if err == nil || !strings.Contains(err.Error(), "start: ") {
		t.Fatalf("err = %v", err)
	}
	if w.calls("WriteRelease") != 0 || w.calls("StartWeb") != 0 {
		t.Errorf("deploy went on without the internal network: %v", w.log)
	}
}

func TestAppWithoutIsolationNeverMakesTheInternalNetwork(t *testing.T) {
	w := newWorld()
	e := newEngine(t, w)
	mustDeploy(t, e, w, digestA)
	delete(w.compose, 1)
	delete(w.webs, 1)
	if err := e.Reconcile(ctx, testApp(t, "")); err != nil {
		t.Fatal(err)
	}
	if w.calls("EnsureInternalNetwork") != 0 {
		t.Errorf("internal network ensured for an app that does not use it: %v", w.log)
	}
}
