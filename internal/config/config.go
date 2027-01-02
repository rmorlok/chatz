// Package config loads the settings for one Chatz process.
package config

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

type Role string

const (
	API      Role = "api"
	Worker   Role = "worker"
	All      Role = "all"
	Migrate  Role = "migrate"
	Operator Role = "operator"
)

// Optional integrations are configured as a unit. A service that uses one
// must require its configuration when that service is enabled.
type Settings struct {
	LocalDevelopment bool            `json:"localDevelopment,omitempty"`
	PublicOrigin     Value           `json:"publicOrigin,omitempty"`
	API              *APISettings    `json:"api,omitempty"`
	Worker           *WorkerSettings `json:"worker,omitempty"`
	Database         *Database       `json:"database,omitempty"`
	Redis            *Redis          `json:"redis,omitempty"`
	Storage          *Storage        `json:"storage,omitempty"`
	Temporal         *Temporal       `json:"temporal,omitempty"`
	OIDC             *OIDC           `json:"oidc,omitempty"`
	AuthProxy        *AuthProxy      `json:"authProxy,omitempty"`
	Model            *Model          `json:"model,omitempty"`
	Inspector        *Inspector      `json:"inspector,omitempty"`
	Telemetry        *Telemetry      `json:"telemetry,omitempty"`
}

// APISettings configures the HTTP listeners and live subscriptions of one API process.
type APISettings struct {
	Address       Value `json:"address,omitempty"`
	HealthAddress Value `json:"healthAddress,omitempty"`
	// MaxLiveViewers bounds concurrent event streams and their dedicated Redis
	// connections. Bound this before go-redis allocates its pool bookkeeping.
	// Zero in Go means the setting was omitted.
	MaxLiveViewers int `json:"maxLiveViewers,omitempty" jsonschema:"minimum=1,maximum=65535"`
}

type WorkerSettings struct {
	HealthAddress Value `json:"healthAddress,omitempty"`
}

type Database struct {
	Provider string `json:"provider" jsonschema:"enum=postgres"`
	Host     Value  `json:"host"`
	Port     Value  `json:"port,omitempty"`
	SSLMode  string `json:"sslMode,omitempty" jsonschema:"enum=disable,enum=require,enum=verify-ca,enum=verify-full"`
	MaxOpen  int    `json:"maxOpen,omitempty" jsonschema:"minimum=1"`
	Database Value  `json:"database"`
	User     Value  `json:"user"`
	Password Value  `json:"password"`
}

type Redis struct {
	Provider string `json:"provider" jsonschema:"enum=redis"`
	Address  Value  `json:"address"`
	Password Value  `json:"password,omitempty"`
}

type Storage struct {
	Provider    string              `json:"provider" jsonschema:"enum=s3"`
	Bucket      Value               `json:"bucket"`
	Region      Value               `json:"region"`
	Endpoint    Value               `json:"endpoint,omitempty"`
	PathStyle   bool                `json:"pathStyle,omitempty"`
	Credentials *StorageCredentials `json:"credentials,omitempty"`
}

type StorageCredentials struct {
	AccessKey Value `json:"accessKey"`
	SecretKey Value `json:"secretKey"`
}

type Temporal struct {
	Address   Value `json:"address"`
	Namespace Value `json:"namespace"`
}

type OIDC struct {
	Issuer       Value `json:"issuer"`
	ClientID     Value `json:"clientId"`
	ClientSecret Value `json:"clientSecret"`
	LoginKey     Value `json:"loginKey"`
}

type AuthProxy struct {
	MarketplaceURL Value `json:"marketplaceUrl"`
	SigningKey     Value `json:"signingKey"`
}

type Model struct {
	APIKey Value `json:"apiKey"`
}

type Inspector struct {
	Enabled bool `json:"enabled"`
}

type Telemetry struct {
	Exporter struct {
		Endpoint Value `json:"endpoint"`
	} `json:"exporter"`
}

// Load uses loopback listeners when no config file is specified.
func Load(path string, role Role) (Settings, error) {
	if path == "" {
		return Decode(strings.NewReader("{}"), role)
	}
	f, err := os.Open(path)
	if err != nil {
		return Settings{}, errors.New("cannot open configuration file")
	}
	defer f.Close()
	return Decode(f, role)
}

func Decode(r io.Reader, role Role) (Settings, error) {
	var raw map[string]any
	dec := yaml.NewDecoder(r)
	// Parser diagnostics can include the literal value of a secret.
	if err := dec.Decode(&raw); err != nil || raw == nil {
		return Settings{}, errors.New("expected a YAML mapping with unique keys")
	}
	if !errors.Is(dec.Decode(new(any)), io.EOF) {
		return Settings{}, errors.New("expected exactly one YAML document")
	}
	cfg := Settings{}
	// Discard inactive sections before validation so a command never reads
	// another role's secret mounts or environment variables.
	switch role {
	case Migrate, Operator:
		if _, ok := raw["database"]; !ok {
			return Settings{}, errors.New("database configuration is required")
		}
		for key := range raw {
			if key == "database" || (role == Operator && (key == "localDevelopment" || key == "publicOrigin")) {
				continue
			}
			delete(raw, key)
		}
	case API, Worker, All:
		if _, login := raw["oidc"]; !login || role == Worker {
			delete(raw, "publicOrigin")
		}
		if role == Worker {
			delete(raw, "api")
			delete(raw, "oidc")
			delete(raw, "authProxy")
			delete(raw, "inspector")
		} else {
			cfg.API = &APISettings{Address: "127.0.0.1:8090", HealthAddress: "127.0.0.1:8091"}
		}
		if role == API {
			delete(raw, "worker")
			delete(raw, "temporal")
			delete(raw, "model")
		} else {
			cfg.Worker = &WorkerSettings{HealthAddress: "127.0.0.1:8092"}
		}
	default:
		return Settings{}, errors.New("invalid service role")
	}
	if err := validateShape(raw); err != nil {
		return Settings{}, err
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return Settings{}, errors.New("configuration must contain JSON-compatible values")
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return Settings{}, err
	}
	if err := cfg.validate(); err != nil {
		return Settings{}, err
	}
	return cfg, nil
}

func (c Settings) validate() error {
	if c.PublicOrigin != "" && !c.validOrigin(c.PublicOrigin) {
		return errors.New("publicOrigin must be an HTTPS origin, except in isolated local development")
	}
	if c.API != nil {
		if !validAddress(c.API.Address) || !validAddress(c.API.HealthAddress) {
			return errors.New("api.address and api.healthAddress must be host:port addresses")
		}
	}
	if c.Worker != nil && !validAddress(c.Worker.HealthAddress) {
		return errors.New("worker.healthAddress must be a host:port address")
	}
	if c.Redis != nil && !validAddress(c.Redis.Address) {
		return errors.New("redis.address must be a host:port address")
	}
	if db := c.Database; db != nil && (db.Host == "" || db.Database == "" || db.User == "" || db.Password == "") {
		return errors.New("database connection settings must be nonempty")
	}
	if db := c.Database; db != nil && db.Port != "" {
		port, err := strconv.ParseUint(string(db.Port), 10, 16)
		if err != nil || port == 0 {
			return errors.New("database.port must be between 1 and 65535")
		}
	}
	if s := c.Storage; s != nil {
		if s.Bucket == "" || s.Region == "" || strings.ContainsAny(string(s.Bucket), "/\\") {
			return errors.New("invalid storage bucket or region")
		}
		if s.Endpoint != "" && !c.ValidURL(s.Endpoint) && !(c.LocalDevelopment && s.Endpoint == "http://seaweedfs:8333") {
			return errors.New("invalid storage.endpoint")
		}
		if s.Credentials != nil && (s.Credentials.AccessKey == "" || s.Credentials.SecretKey == "") {
			return errors.New("storage credentials must be nonempty")
		}
	}
	if c.Temporal != nil && (!validAddress(c.Temporal.Address) || c.Temporal.Namespace == "") {
		return errors.New("invalid Temporal address or namespace")
	}
	if c.AuthProxy != nil && (!c.ValidURL(c.AuthProxy.MarketplaceURL) || c.AuthProxy.SigningKey == "") {
		return errors.New("invalid authProxy.marketplaceUrl or missing signing key")
	}
	if oidc := c.OIDC; oidc != nil {
		if c.Database == nil {
			return errors.New("database configuration is required for OIDC login")
		}
		if c.PublicOrigin == "" {
			return errors.New("publicOrigin is required for OIDC login")
		}
		if !c.ValidURL(oidc.Issuer) || oidc.ClientID == "" || oidc.ClientSecret == "" {
			return errors.New("invalid OIDC issuer or missing client credentials")
		}
		key, err := hex.DecodeString(string(oidc.LoginKey))
		if err != nil || len(key) != 32 || oidc.LoginKey == oidc.ClientSecret {
			return errors.New("oidc.loginKey must contain 64 hex characters and differ from the client secret")
		}
	}
	if c.Model != nil && c.Model.APIKey == "" {
		return errors.New("missing model.apiKey")
	}
	return nil
}

func validAddress(v Value) bool {
	_, port, err := net.SplitHostPort(string(v))
	if err != nil {
		return false
	}
	_, err = strconv.ParseUint(port, 10, 16)
	return err == nil
}

func (c Settings) validOrigin(v Value) bool {
	if !c.ValidURL(v) {
		return false
	}
	u, _ := url.Parse(string(v))
	path := u.EscapedPath()
	return path == "" || path == "/"
}

// ValidURL checks a service endpoint before using it for configuration or
// discovery. Only local development permits HTTP on the local test hosts.
func (c Settings) ValidURL(v Value) bool {
	u, err := url.Parse(string(v))
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(string(v), "#") {
		return false
	}
	if strings.HasSuffix(u.Host, ":") {
		return false
	}
	if u.Port() != "" {
		port, err := strconv.ParseUint(u.Port(), 10, 16)
		if err != nil || port == 0 {
			return false
		}
	}
	if u.Scheme == "https" {
		return true
	}
	host := u.Hostname()
	return c.LocalDevelopment && u.Scheme == "http" &&
		(host == "localhost" || net.ParseIP(host).IsLoopback() || strings.HasSuffix(host, ".local.test"))
}

// Value is a resolved literal, environment variable or mounted file. Decode
// only after schema validation and after discarding unused role settings.
type Value string

type environment struct {
	EnvVar  string  `json:"envVar" jsonschema:"pattern=^[A-Za-z_][A-Za-z0-9_]*$"`
	Default *string `json:"default,omitempty"`
}

type file struct {
	Path string `json:"path" jsonschema:"minLength=1"`
}

func (v *Value) UnmarshalJSON(data []byte) error {
	if bytes.HasPrefix(data, []byte{'"'}) {
		return json.Unmarshal(data, (*string)(v))
	}
	var ref struct {
		environment
		file
	}
	if err := json.Unmarshal(data, &ref); err != nil {
		return errors.New("invalid value reference")
	}
	if ref.EnvVar != "" {
		s, ok := os.LookupEnv(ref.EnvVar)
		if !ok && ref.Default != nil {
			s = *ref.Default
		} else if !ok || s == "" {
			return fmt.Errorf("missing or empty environment variable %s", ref.EnvVar)
		}
		*v = Value(s)
		return nil
	}
	content, err := os.ReadFile(ref.Path)
	if err != nil {
		return errors.New("cannot read a referenced configuration file")
	}
	// Remove one newline from mounted secrets without stripping spaces.
	*v = Value(strings.TrimSuffix(strings.TrimSuffix(string(content), "\n"), "\r"))
	if *v == "" {
		return errors.New("referenced configuration file is empty")
	}
	return nil
}
