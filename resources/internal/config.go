package resources

import (
	"errors"
	"fmt"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

type (
	Config struct {
		BindAddr        string
		DatabasePath    string
		HTTP            HTTPConfig
		StaleAfter      time.Duration
		LemonadeTimeout time.Duration
		RentedHostTTL   time.Duration
	}
	HTTPConfig struct{ ReadHeaderTimeout time.Duration }
	configFile struct {
		BindAddr        string         `yaml:"bind_addr"`
		DatabasePath    string         `yaml:"database_path"`
		HTTP            httpConfigFile `yaml:"http"`
		StaleAfter      string         `yaml:"stale_after"`
		LemonadeTimeout string         `yaml:"lemonade_timeout"`
		RentedHostTTL   string         `yaml:"rented_host_ttl"`
	}
	httpConfigFile struct {
		ReadHeaderTimeout string `yaml:"read_header_timeout"`
	}
)

// defaultRentedHostTTL applies when the config leaves rented_host_ttl out.
const defaultRentedHostTTL = 2 * time.Hour

func LoadConfig() (*Config, error) { return LoadConfigFromPath(configPath()) }

func LoadConfigFromPath(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading resources config %s: %w", path, err)
	}
	var file configFile
	if err := yaml.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("parsing resources config %s: %w", path, err)
	}
	readHeaderTimeout, err := time.ParseDuration(file.HTTP.ReadHeaderTimeout)
	if err != nil {
		return nil, fmt.Errorf("parsing http.read_header_timeout: %w", err)
	}
	staleAfter, err := time.ParseDuration(file.StaleAfter)
	if err != nil {
		return nil, fmt.Errorf("parsing stale_after: %w", err)
	}
	lemonadeTimeout := 10 * time.Second
	if file.LemonadeTimeout != "" {
		lemonadeTimeout, err = time.ParseDuration(file.LemonadeTimeout)
		if err != nil || lemonadeTimeout <= 0 {
			return nil, errors.New("lemonade_timeout must be a positive duration")
		}
	}
	rentedHostTTL := defaultRentedHostTTL
	if file.RentedHostTTL != "" {
		rentedHostTTL, err = time.ParseDuration(file.RentedHostTTL)
		if err != nil {
			return nil, fmt.Errorf("parsing rented_host_ttl: %w", err)
		}
	}
	cfg := &Config{
		BindAddr: file.BindAddr, DatabasePath: file.DatabasePath,
		HTTP: HTTPConfig{ReadHeaderTimeout: readHeaderTimeout}, StaleAfter: staleAfter, LemonadeTimeout: lemonadeTimeout,
		RentedHostTTL: rentedHostTTL,
	}
	switch {
	case cfg.BindAddr == "":
		return nil, errors.New("bind_addr is required")
	case cfg.DatabasePath == "":
		return nil, errors.New("database_path is required")
	case cfg.HTTP.ReadHeaderTimeout <= 0:
		return nil, errors.New("http.read_header_timeout must be positive")
	case cfg.StaleAfter <= 0:
		return nil, errors.New("stale_after must be positive")
	case cfg.RentedHostTTL <= cfg.StaleAfter:
		return nil, errors.New("rented_host_ttl must be longer than stale_after")
	}
	return cfg, nil
}

func configPath() string {
	if path := os.Getenv("RESOURCES_CONFIG_PATH"); path != "" {
		return path
	}
	return "config/config.yaml"
}
