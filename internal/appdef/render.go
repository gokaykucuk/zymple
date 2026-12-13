package appdef

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// Labels put on every container Zymple starts.
const (
	LabelApp     = "zymple.app"
	LabelRelease = "zymple.release"
	LabelRole    = "zymple.role"
	RoleWeb      = "web"
	RoleService  = "service"
)

// Repository is the image repository of an app inside the embedded registry.
func Repository(app string) string { return "zymple/" + app }

// ImageRef is the digest-pinned image reference of a release.
func ImageRef(app, digest string) string { return Repository(app) + "@" + digest }

// Network is the Docker network shared by an app's containers.
func Network(app string) string { return "zymple-" + app }

// Project is the compose project name of an app.
func Project(app string) string { return "zymple-" + app }

// WebService is the compose service name of a release's web container.
// Each release gets its own name so two can run side by side.
func WebService(service string, release int) string {
	return fmt.Sprintf("%s-r%d", service, release)
}

// RenderInput is what a release adds to the reviewed compose file.
type RenderInput struct {
	Release int
	Digest  string
	// Images holds the digest of each extra image the app declares.
	Images map[string]string
	// Port is the loopback port the web container is published on.
	Port int
	// Env is injected into every service that does not have its own env
	// (DATABASE_URL, REDIS_URL).
	Env map[string]string
	// Dir is the release's directory, where the compose file and the
	// rendered env files are written. It is needed only when a service has
	// its own env.
	Dir string
}

// Rendered is what a release runs: the compose file, and the files it
// refers to that must be written next to it.
type Rendered struct {
	Compose []byte
	// Files maps a file name inside the release's directory to its content.
	// They hold secrets and are written with mode 0600.
	Files map[string][]byte
}

// Render produces the compose file Zymple actually runs for one release.
func (a *App) Render(in RenderInput) (*Rendered, error) {
	files, err := a.serviceEnvFiles()
	if err != nil {
		return nil, err
	}
	if len(files) > 0 && !filepath.IsAbs(in.Dir) {
		return nil, errors.New("rendering a service env file needs the release directory")
	}
	services := map[string]any{}
	for name, svc := range a.Compose.Services {
		target, out, err := a.renderService(name, svc, in)
		if err != nil {
			return nil, err
		}
		services[target] = out
	}
	networks := map[string]any{"default": map[string]any{"name": Network(a.Name), "external": true}}
	if a.UsesInternalNetwork() {
		networks[NetworkInternal] = map[string]any{"name": InternalNetwork(a.Name), "external": true}
	}
	doc := map[string]any{
		"name":     Project(a.Name),
		"services": services,
		"networks": networks,
	}
	if len(a.Compose.Volumes) > 0 {
		volumes := map[string]any{}
		for _, v := range a.Compose.Volumes {
			volumes[v] = map[string]any{}
		}
		doc["volumes"] = volumes
	}
	data, err := yaml.Marshal(doc)
	if err != nil {
		return nil, err
	}
	// Compose interpolates "$" in every string; escape what is left so env
	// values pass through literally.
	return &Rendered{Compose: []byte(strings.ReplaceAll(string(data), "$", "$$")), Files: files}, nil
}

// renderService returns the name a service runs under in the release and
// its rendered settings.
func (a *App) renderService(name string, svc map[string]any, in RenderInput) (string, map[string]any, error) {
	out := make(map[string]any, len(svc)+8)
	for key, val := range svc {
		out[key] = val
	}
	env, err := Environment(svc)
	if err != nil {
		return "", nil, err
	}
	if !a.Services[name].OwnEnv {
		for key, val := range in.Env {
			env[key] = val
		}
	}
	out["environment"] = env
	digest, err := a.serviceDigest(name, in)
	if err != nil {
		return "", nil, err
	}
	out["image"] = ImageRef(a.Name, digest)
	out["pull_policy"] = "never"
	out["security_opt"] = []string{"no-new-privileges:true"}
	if _, ok := out["restart"]; !ok {
		out["restart"] = "unless-stopped"
	}
	if envFile := a.serviceEnvFile(name, in.Dir); envFile != "" {
		// "raw" stops compose from interpolating "$" inside secret values.
		out["env_file"] = []any{map[string]any{"path": envFile, "format": "raw"}}
	}
	if networks := a.serviceNetworks(name); networks != nil {
		out["networks"] = networks
	}
	labels := map[string]string{LabelApp: a.Name, LabelRelease: fmt.Sprint(in.Release), LabelRole: RoleService}
	target := name
	if name == a.Web.Service {
		labels[LabelRole] = RoleWeb
		target = WebService(name, in.Release)
		out["ports"] = []string{fmt.Sprintf("127.0.0.1:%d:%d", in.Port, a.Web.Port)}
	}
	out["labels"] = labels
	return target, out, nil
}

// serviceNetworks is a service's networks setting, or nil for the default.
// The web service runs under a per-release name, so it carries its compose
// name as an alias on every network it joins.
func (a *App) serviceNetworks(name string) map[string]any {
	internal := a.UsesInternalNetwork()
	switch {
	case name == a.Web.Service && internal:
		return map[string]any{
			"default":       map[string]any{"aliases": []string{name}},
			NetworkInternal: map[string]any{"aliases": []string{name}},
		}
	case name == a.Web.Service:
		return map[string]any{"default": map[string]any{"aliases": []string{name}}}
	case a.Services[name].Network == NetworkInternal:
		return map[string]any{NetworkInternal: map[string]any{}}
	case internal:
		return map[string]any{"default": map[string]any{}, NetworkInternal: map[string]any{}}
	}
	return nil
}

// serviceEnvFile is the env file a service reads, or "" for none: the app's
// env file, or for a service with its own env the file rendered for it.
func (a *App) serviceEnvFile(service, dir string) string {
	opts := a.Services[service]
	if !opts.OwnEnv {
		return a.EnvFile()
	}
	if len(opts.Env) == 0 {
		return ""
	}
	return filepath.Join(dir, ServiceEnvFile(service))
}

// serviceDigest is the digest a service runs in a release: the app's own
// image, or the extra image its placeholder names.
func (a *App) serviceDigest(service string, in RenderInput) (string, error) {
	image := a.Compose.Image(service)
	if image == "" {
		return in.Digest, nil
	}
	digest, ok := in.Images[image]
	if !ok {
		return "", fmt.Errorf("service %s: the release has no image %q", service, image)
	}
	return digest, nil
}

// OtherServices returns the compose services that are not the web service.
func (a *App) OtherServices() []string {
	var names []string
	for _, name := range a.Compose.ServiceNames() {
		if name != a.Web.Service {
			names = append(names, name)
		}
	}
	return names
}
