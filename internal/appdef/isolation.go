package appdef

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// NetworkInternal is the only value a service's network option takes: the
// service joins the app's internal network and nothing else.
const NetworkInternal = "internal"

// envKeyRe is what a variable listed under a service's env may be called.
var envKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

// ServiceOptions narrows what one compose service gets from Zymple.
type ServiceOptions struct {
	// OwnEnv is true when env was given. The service then gets only the
	// variables in Env, copied from the app's env file, and none of the
	// managed services' URLs. An empty Env means no variables at all.
	OwnEnv bool
	Env    []string
	// Network is "" or NetworkInternal.
	Network string
}

// UnmarshalYAML implements yaml.Unmarshaler. It is strict on its own because
// a custom unmarshaler does not inherit the decoder's KnownFields: an unknown
// key, or "env:" left empty, must not quietly fall back to the shared env.
func (s *ServiceOptions) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return errors.New("must be a mapping")
	}
	seen := map[string]bool{}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, val := node.Content[i], node.Content[i+1]
		if seen[key.Value] {
			return fmt.Errorf("key %q is given twice", key.Value)
		}
		seen[key.Value] = true
		switch key.Value {
		case "env":
			keys, err := envListNode(val)
			if err != nil {
				return err
			}
			s.OwnEnv, s.Env = true, keys
		case "network":
			if val.Kind != yaml.ScalarNode || val.ShortTag() != "!!str" {
				return fmt.Errorf("network must be %q", NetworkInternal)
			}
			s.Network = val.Value
		default:
			return fmt.Errorf("unknown key %q", key.Value)
		}
	}
	return nil
}

func envListNode(n *yaml.Node) ([]string, error) {
	if n.Kind != yaml.SequenceNode {
		return nil, errors.New("env must be a list of variable names; use [] for none")
	}
	keys := make([]string, 0, len(n.Content))
	for _, item := range n.Content {
		if item.Kind != yaml.ScalarNode {
			return nil, errors.New("env must be a list of variable names")
		}
		keys = append(keys, item.Value)
	}
	return keys, nil
}

// validateServices checks the services block against the compose file.
func (a *App) validateServices(compose *Compose) error {
	reserved := make(map[string]bool, len(reservedEnv)+2)
	for name := range reservedEnv {
		reserved[name] = true
	}
	for _, name := range a.InjectedEnv() {
		reserved[name] = true
	}
	for _, name := range sortedKeys(a.Services) {
		opts := a.Services[name]
		svc, ok := compose.Services[name]
		if !ok {
			return fmt.Errorf("services.%s is not a service in the compose file", name)
		}
		if opts.Network != "" && opts.Network != NetworkInternal {
			return fmt.Errorf("services.%s.network must be %q", name, NetworkInternal)
		}
		if opts.Network == NetworkInternal && name == a.Web.Service {
			return fmt.Errorf("services.%s.network: the web service cannot be internal; Caddy reaches it on a published port", name)
		}
		if err := checkServiceEnv(name, opts.Env, svc, reserved); err != nil {
			return err
		}
	}
	return nil
}

// checkServiceEnv checks the variable names a service lists under env.
func checkServiceEnv(service string, keys []string, svc map[string]any, reserved map[string]bool) error {
	composeEnv, err := Environment(svc)
	if err != nil {
		return err
	}
	seen := make(map[string]bool, len(keys))
	for _, key := range keys {
		switch {
		case !envKeyRe.MatchString(key):
			return fmt.Errorf("services.%s.env: %q must match %s", service, key, envKeyRe)
		case seen[key]:
			return fmt.Errorf("services.%s.env: %s is listed twice", service, key)
		case reserved[key]:
			return fmt.Errorf("services.%s.env: %s is a managed service URL, which a service with its own env never gets", service, key)
		}
		if _, set := composeEnv[key]; set {
			return fmt.Errorf("services.%s.env: %s is also set under environment in the compose file", service, key)
		}
		seen[key] = true
	}
	return nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// InternalNetwork is the Docker network, created with --internal, that the
// app's isolated services join. It has no route out of the host.
func InternalNetwork(app string) string { return Network(app) + "-internal" }

// UsesInternalNetwork reports whether any service is isolated on the
// internal network. Only then is that network created and rendered.
func (a *App) UsesInternalNetwork() bool {
	for _, opts := range a.Services {
		if opts.Network == NetworkInternal {
			return true
		}
	}
	return false
}

// ServiceEnvFile is the name, inside a release's directory, of the env file
// rendered for a service with its own env.
func ServiceEnvFile(service string) string { return service + ".env" }

// ParseEnvFile reads an env file the way docker compose reads one with
// format "raw" (docker/cli's kvfile): lines are split on the first "=",
// leading white space is dropped, blank lines and lines starting with "#" are
// skipped, and the value is taken literally to the end of the line. A line
// without "=" is a name compose looks up in its own environment; it carries
// no value here, so it is left out. A later line wins over an earlier one.
func ParseEnvFile(r io.Reader) (map[string]string, error) {
	env := map[string]string{}
	scanner := bufio.NewScanner(r)
	for n := 1; scanner.Scan(); n++ {
		raw := scanner.Bytes()
		if !utf8.Valid(raw) {
			return nil, fmt.Errorf("line %d is not valid UTF-8", n)
		}
		if n == 1 {
			raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
		}
		line := strings.TrimLeftFunc(string(raw), unicode.IsSpace)
		if line == "" || line[0] == '#' {
			continue
		}
		key, value, hasValue := strings.Cut(line, "=")
		if key == "" {
			return nil, fmt.Errorf("line %d has no variable name", n)
		}
		if strings.ContainsAny(key, " \t") {
			return nil, fmt.Errorf("line %d: variable name contains white space", n)
		}
		if hasValue {
			env[key] = value
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return env, nil
}

// FormatEnvFile writes the listed variables in the format ParseEnvFile
// reads, so that reading the result gives back exactly those values. A value
// the format cannot carry is refused rather than changed.
func FormatEnvFile(keys []string, env map[string]string) ([]byte, error) {
	var b bytes.Buffer
	for _, key := range keys {
		if !envKeyRe.MatchString(key) {
			return nil, fmt.Errorf("%q is not a variable name", key)
		}
		value, ok := env[key]
		if !ok {
			return nil, fmt.Errorf("%s is not set", key)
		}
		// A line ends at "\n", and a "\r" before the end of a line is
		// dropped by the reader.
		if strings.Contains(value, "\n") || strings.HasSuffix(value, "\r") {
			return nil, fmt.Errorf("the value of %s cannot be written to an env file", key)
		}
		b.WriteString(key)
		b.WriteByte('=')
		b.WriteString(value)
		b.WriteByte('\n')
	}
	return b.Bytes(), nil
}

// readEnvFile parses the app's env file. An app without one has no
// variables.
func (a *App) readEnvFile() (map[string]string, error) {
	path := a.EnvFile()
	if path == "" {
		return map[string]string{}, nil
	}
	data, err := readLimited(path)
	if err != nil {
		return nil, err
	}
	env, err := ParseEnvFile(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("env file: %w", err)
	}
	return env, nil
}

// serviceEnvFiles renders the env file of each service that has its own env
// and lists variables, by file name. The app's env file is read only if
// one is needed.
func (a *App) serviceEnvFiles() (map[string][]byte, error) {
	files := map[string][]byte{}
	var env map[string]string
	for _, name := range sortedKeys(a.Services) {
		opts := a.Services[name]
		if len(opts.Env) == 0 {
			continue
		}
		if env == nil {
			var err error
			if env, err = a.readEnvFile(); err != nil {
				return nil, err
			}
		}
		for _, key := range opts.Env {
			if _, ok := env[key]; !ok {
				return nil, fmt.Errorf("service %s: env %s is not set in the app's env file", name, key)
			}
		}
		data, err := FormatEnvFile(opts.Env, env)
		if err != nil {
			return nil, fmt.Errorf("service %s: %w", name, err)
		}
		files[ServiceEnvFile(name)] = data
	}
	return files, nil
}
