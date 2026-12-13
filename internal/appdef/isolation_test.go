package appdef

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const isolationApp = `name: shop
domains: [shop.example.com]
web: { service: web, port: 3000 }
postgres: { version: 17, env: SHOP_DB }
redis: {}
images: [ocr]
`

const isolationCompose = `services:
  web:
    image: ${IMAGE}
  worker:
    image: ${IMAGE}
    environment: { QUEUE: default }
  ocr:
    image: ${IMAGE_OCR}
    environment: { PORT: "8001" }
`

func parseIsolation(services string) (*App, error) {
	return Parse([]byte(isolationApp+services), []byte(isolationCompose))
}

func TestServicesBlockIsParsed(t *testing.T) {
	app, err := parseIsolation("services:\n  ocr:\n    env: [MARKITDOWN_API_KEY, lower_case]\n    network: internal\n  worker: { env: [] }\n")
	if err != nil {
		t.Fatal(err)
	}
	ocr, worker := app.Services["ocr"], app.Services["worker"]
	if !ocr.OwnEnv || !reflect.DeepEqual(ocr.Env, []string{"MARKITDOWN_API_KEY", "lower_case"}) || ocr.Network != NetworkInternal {
		t.Errorf("ocr = %+v", ocr)
	}
	if !worker.OwnEnv || len(worker.Env) != 0 || worker.Network != "" {
		t.Errorf("worker = %+v", worker)
	}
	if !app.UsesInternalNetwork() {
		t.Error("UsesInternalNetwork = false")
	}
	if app, err := parseIsolation("services:\n  ocr: { env: [A] }\n"); err != nil || app.UsesInternalNetwork() {
		t.Errorf("env alone: %v, internal %v", err, app != nil && app.UsesInternalNetwork())
	}
	if app, err := parseIsolation(""); err != nil || app.Services != nil || app.UsesInternalNetwork() {
		t.Errorf("no services block: %v", err)
	}
}

func TestServicesBlockIsValidated(t *testing.T) {
	cases := map[string]string{
		"services:\n  pdf: { env: [] }\n":                                        "not a service in the compose file",
		"services:\n  web: { network: internal }\n":                              "web service cannot be internal",
		"services:\n  ocr: { network: none }\n":                                  `network must be "internal"`,
		"services:\n  ocr: { network: [internal] }\n":                            `network must be "internal"`,
		"services:\n  ocr: { network: true }\n":                                  `network must be "internal"`,
		"services:\n  ocr: { env: }\n":                                           "env must be a list",
		"services:\n  ocr: { env: KEY }\n":                                       "env must be a list",
		"services:\n  ocr: { env: [[A]] }\n":                                     "env must be a list of variable names",
		"services:\n  ocr: { env: [A, A] }\n":                                    "listed twice",
		"services:\n  ocr: { env: [1A] }\n":                                      "must match",
		"services:\n  ocr: { env: [A-B] }\n":                                     "must match",
		"services:\n  ocr: { env: [\"A B\"] }\n":                                 "must match",
		"services:\n  ocr: { env: [\"\"] }\n":                                    "must match",
		"services:\n  ocr: { env: [SHOP_DB] }\n":                                 "managed service URL",
		"services:\n  ocr: { env: [REDIS_URL] }\n":                               "managed service URL",
		"services:\n  ocr: { env: [DATABASE_URL] }\n":                            "managed service URL",
		"services:\n  ocr: { env: [PORT] }\n":                                    "also set under environment",
		"services:\n  ocr: { env: [], cap_drop: [ALL] }\n":                       `unknown key "cap_drop"`,
		"services:\n  ocr: [env]\n":                                              "must be a mapping",
		"services:\n  ocr: { env: [A], network: internal, network: internal }\n": "given twice",
	}
	for services, want := range cases {
		_, err := parseIsolation(services)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want an error containing %q", services, err, want)
		}
	}
}

// renderDoc is the part of a rendered compose file the isolation tests read.
type renderDoc struct {
	Services map[string]map[string]any `yaml:"services"`
	Networks map[string]map[string]any `yaml:"networks"`
}

func renderIsolation(t *testing.T, services, env string) (*Rendered, renderDoc, string) {
	t.Helper()
	app, err := parseIsolation(services)
	if err != nil {
		t.Fatal(err)
	}
	app.Dir = t.TempDir()
	if env != "" {
		if err := os.WriteFile(filepath.Join(app.Dir, "env"), []byte(env), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dir := "/var/lib/zymple/apps/shop/releases/3"
	r, err := app.Render(RenderInput{Release: 3, Digest: "sha256:" + strings.Repeat("a", 64), Port: 20003,
		Images: map[string]string{"ocr": "sha256:" + strings.Repeat("b", 64)},
		Env:    map[string]string{"SHOP_DB": "postgres://shop@postgres/shop", "REDIS_URL": "redis://redis:6379/0"},
		Dir:    dir})
	if err != nil {
		t.Fatal(err)
	}
	var doc renderDoc
	if err := yaml.Unmarshal(r.Compose, &doc); err != nil {
		t.Fatal(err)
	}
	return r, doc, app.Dir
}

func TestRenderIsolatedService(t *testing.T) {
	r, doc, appDir := renderIsolation(t, "services:\n  ocr: { env: [MARKITDOWN_API_KEY], network: internal }\n",
		"MARKITDOWN_API_KEY=k$y with spaces \nSECRET=s\n")
	if got := string(r.Files["ocr.env"]); got != "MARKITDOWN_API_KEY=k$y with spaces \n" || len(r.Files) != 1 {
		t.Errorf("files = %q", r.Files)
	}
	ocr, worker, web := doc.Services["ocr"], doc.Services["worker"], doc.Services["web-r3"]

	// ocr: its own file, none of the managed URLs, only the internal network.
	if files := ocr["env_file"].([]any); len(files) != 1 ||
		files[0].(map[string]any)["path"] != "/var/lib/zymple/apps/shop/releases/3/ocr.env" || files[0].(map[string]any)["format"] != "raw" {
		t.Errorf("ocr env_file = %v", ocr["env_file"])
	}
	if env := ocr["environment"].(map[string]any); len(env) != 1 || env["PORT"] != "8001" {
		t.Errorf("ocr environment = %v", env)
	}
	if nets := ocr["networks"].(map[string]any); len(nets) != 1 || nets["internal"] == nil {
		t.Errorf("ocr networks = %v", nets)
	}

	// The others keep the shared env and join both networks.
	shared := filepath.Join(appDir, "env")
	for name, svc := range map[string]map[string]any{"web": web, "worker": worker} {
		if files := svc["env_file"].([]any); files[0].(map[string]any)["path"] != shared {
			t.Errorf("%s env_file = %v", name, files)
		}
		if env := svc["environment"].(map[string]any); env["SHOP_DB"] == nil || env["REDIS_URL"] == nil {
			t.Errorf("%s environment = %v", name, env)
		}
		nets := svc["networks"].(map[string]any)
		if len(nets) != 2 {
			t.Errorf("%s networks = %v", name, nets)
		}
		if _, ok := nets["default"]; !ok {
			t.Errorf("%s is not on the shared network: %v", name, nets)
		}
		if _, ok := nets["internal"]; !ok {
			t.Errorf("%s is not on the internal network: %v", name, nets)
		}
	}
	for _, net := range []string{"default", "internal"} {
		aliases := web["networks"].(map[string]any)[net].(map[string]any)["aliases"].([]any)
		if len(aliases) != 1 || aliases[0] != "web" {
			t.Errorf("web aliases on %s = %v", net, aliases)
		}
	}
	if doc.Networks["internal"]["name"] != "zymple-shop-internal" || doc.Networks["internal"]["external"] != true ||
		doc.Networks["default"]["name"] != "zymple-shop" {
		t.Errorf("networks = %v", doc.Networks)
	}
	// The secret never reaches the compose file itself.
	if bytes.Contains(r.Compose, []byte("k$y")) || bytes.Contains(r.Compose, []byte("SECRET")) {
		t.Errorf("env values leaked into the compose file:\n%s", r.Compose)
	}
}

func TestRenderEmptyEnvGetsNothing(t *testing.T) {
	r, doc, _ := renderIsolation(t, "services:\n  worker: { env: [] }\n", "")
	worker := doc.Services["worker"]
	if worker["env_file"] != nil || len(r.Files) != 0 {
		t.Errorf("worker env_file = %v, files %v", worker["env_file"], r.Files)
	}
	if env := worker["environment"].(map[string]any); len(env) != 1 || env["QUEUE"] != "default" {
		t.Errorf("worker environment = %v", env)
	}
	// Without an isolated service nothing changes about the networks.
	if len(doc.Networks) != 1 || worker["networks"] != nil {
		t.Errorf("networks = %v, worker networks = %v", doc.Networks, worker["networks"])
	}
}

func TestRenderNetworkOnlyKeepsTheSharedEnv(t *testing.T) {
	_, doc, appDir := renderIsolation(t, "services:\n  ocr: { network: internal }\n", "A=1\n")
	ocr := doc.Services["ocr"]
	if files := ocr["env_file"].([]any); files[0].(map[string]any)["path"] != filepath.Join(appDir, "env") {
		t.Errorf("ocr env_file = %v", files)
	}
	if nets := ocr["networks"].(map[string]any); len(nets) != 1 || nets["internal"] == nil {
		t.Errorf("ocr networks = %v", nets)
	}
}

func TestRenderFailsWithoutAListedVariable(t *testing.T) {
	for name, env := range map[string]string{"no env file": "", "absent": "OTHER=1\n", "bare name": "MARKITDOWN_API_KEY\n"} {
		app, err := parseIsolation("services:\n  ocr: { env: [MARKITDOWN_API_KEY] }\n")
		if err != nil {
			t.Fatal(err)
		}
		app.Dir = t.TempDir()
		if env != "" {
			if err := os.WriteFile(filepath.Join(app.Dir, "env"), []byte(env), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		_, err = app.Render(RenderInput{Release: 1, Digest: "sha256:" + strings.Repeat("a", 64),
			Images: map[string]string{"ocr": "sha256:" + strings.Repeat("b", 64)}, Dir: "/r/1"})
		if err == nil || err.Error() != "service ocr: env MARKITDOWN_API_KEY is not set in the app's env file" {
			t.Errorf("%s: %v", name, err)
		}
	}
	app, _ := parseIsolation("services:\n  ocr: { env: [K] }\n")
	app.Dir = t.TempDir()
	if err := os.WriteFile(filepath.Join(app.Dir, "env"), []byte("K=v\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := app.Render(RenderInput{Release: 1, Images: map[string]string{"ocr": "x"}}); err == nil {
		t.Error("rendered a service env file without knowing where it goes")
	}
}

// An app without a services block must render exactly what it did before
// the block existed, or upgrading Zymple would recreate its containers.
func TestRenderWithoutServicesIsUnchanged(t *testing.T) {
	want, err := os.ReadFile("testdata/render-without-services.golden")
	if err != nil {
		t.Fatal(err)
	}
	app, err := Parse([]byte(validApp), []byte(validCompose))
	if err != nil {
		t.Fatal(err)
	}
	app.Dir = t.TempDir()
	if err := os.WriteFile(filepath.Join(app.Dir, "env"), []byte("A=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := app.Render(RenderInput{Release: 7, Digest: "sha256:" + strings.Repeat("c", 64), Port: 20123,
		Images: map[string]string{}, Env: map[string]string{"DATABASE_URL": "postgres://app:p$ss@postgres/app", "REDIS_URL": "redis://redis:6379/0"},
		Dir: "/var/lib/zymple/apps/shop/releases/7"})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.ReplaceAll(string(r.Compose), app.Dir, "APPDIR"); got != string(want) {
		t.Errorf("render changed for an app without services:\n%s", got)
	}
	if len(r.Files) != 0 {
		t.Errorf("files = %v", r.Files)
	}
}

func TestCapDrop(t *testing.T) {
	compose := func(capDrop string) []byte {
		return []byte("services:\n  web:\n    image: ${IMAGE}\n    cap_drop: " + capDrop + "\n")
	}
	app := "name: shop\ndomains: [shop.example.com]\nweb: { service: web, port: 3000 }\n"
	for _, ok := range []string{"[ALL]", "[NET_RAW, CAP_SYS_CHROOT]", "[]"} {
		parsed, err := Parse([]byte(app), compose(ok))
		if err != nil {
			t.Errorf("cap_drop %s: %v", ok, err)
			continue
		}
		parsed.Dir = t.TempDir()
		r, err := parsed.Render(RenderInput{Release: 1, Digest: "sha256:" + strings.Repeat("a", 64)})
		if err != nil || !bytes.Contains(r.Compose, []byte("cap_drop:")) {
			t.Errorf("cap_drop %s is not rendered: %v", ok, err)
		}
	}
	for _, bad := range []string{"ALL", "[all]", "[1]", "[\"NET RAW\"]", "[{a: b}]", "[A]"} {
		if _, err := Parse([]byte(app), compose(bad)); err == nil {
			t.Errorf("cap_drop %s was accepted", bad)
		}
	}
}

func TestParseEnvFile(t *testing.T) {
	in := "\xEF\xBB\xBF# comment\nA=1\n  B= two  \nC=has=eq\nD=\"quoted\"\nE=$HOME\n\nH=trail \r\nI=#x\r\nJ=\nK=a\\nb\nL=x # y\n\t M=tab\nBARE\n#N=no\nA=again\nR=a\rb\n"
	got, err := ParseEnvFile(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"A": "again", "B": " two  ", "C": "has=eq", "D": `"quoted"`, "E": "$HOME", "H": "trail ",
		"I": "#x", "J": "", "K": `a\nb`, "L": "x # y", "M": "tab", "R": "a\rb"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	for _, bad := range []string{"=v\n", "A B=1\n", "A\tB=1\n", "export A=1\n", "A=\xff\n", "A=" + strings.Repeat("x", 70000) + "\n"} {
		if _, err := ParseEnvFile(strings.NewReader(bad)); err == nil {
			t.Errorf("%.20q was accepted", bad)
		}
	}
}

func TestFormatEnvFile(t *testing.T) {
	env := map[string]string{"A": " lead and trail ", "B": "$x 'q' \"d\" # c", "C": "", "D": "a\rb"}
	data, err := FormatEnvFile([]string{"B", "A", "C", "D"}, env)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "B=$x 'q' \"d\" # c\nA= lead and trail \nC=\nD=a\rb\n" {
		t.Errorf("formatted %q", data)
	}
	back, err := ParseEnvFile(bytes.NewReader(data))
	if err != nil || !reflect.DeepEqual(back, env) {
		t.Errorf("round trip = %q, %v", back, err)
	}
	for _, bad := range []map[string]string{{"A": "x\ny"}, {"A": "x\r"}, {}} {
		if _, err := FormatEnvFile([]string{"A"}, bad); err == nil {
			t.Errorf("%q was formatted", bad)
		}
	}
	if _, err := FormatEnvFile([]string{"A=B"}, map[string]string{"A=B": "x"}); err == nil {
		t.Error("a bad name was formatted")
	}
}

// FuzzEnvFile checks that whatever ParseEnvFile reads, FormatEnvFile either
// refuses or writes something that reads back as the same values.
func FuzzEnvFile(f *testing.F) {
	f.Add("A=1\nB= x \n# c\n")
	f.Add("\xEF\xBB\xBFA=\r\r\nB=a\rb")
	f.Add("  A=$HOME\nA=2\nBARE\n")
	f.Fuzz(func(t *testing.T, in string) {
		env, err := ParseEnvFile(strings.NewReader(in))
		if err != nil {
			return
		}
		var keys []string
		for _, k := range sortedKeys(env) {
			if envKeyRe.MatchString(k) {
				keys = append(keys, k)
			}
		}
		data, err := FormatEnvFile(keys, env)
		if err != nil {
			return
		}
		back, err := ParseEnvFile(bytes.NewReader(data))
		if err != nil {
			t.Fatalf("formatted file does not parse: %v\n%q", err, data)
		}
		for _, k := range keys {
			if back[k] != env[k] {
				t.Fatalf("%s: %q became %q", k, env[k], back[k])
			}
		}
		if len(back) != len(keys) {
			t.Fatalf("read back %d variables, wrote %d", len(back), len(keys))
		}
	})
}
