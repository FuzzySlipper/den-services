package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"regexp"
	"strings"
	"time"
)

const defaultBuildQueuePoll = 5 * time.Second

type buildConfig struct {
	WaitForWorker       bool                       `json:"wait_for_worker"`
	ProbeTimeoutSeconds int                        `json:"probe_timeout_seconds"`
	QueuePollSeconds    int                        `json:"queue_poll_seconds"`
	Hosts               []buildHost                `json:"hosts"`
	Toolchains          map[string]string          `json:"toolchains"`
	Repositories        map[string]buildRepository `json:"repositories"`
}

type buildHost struct {
	ID           string   `json:"id"`
	Enabled      bool     `json:"enabled"`
	SSH          []string `json:"ssh"`
	SourceRoot   string   `json:"source_root"`
	BuildRoot    string   `json:"build_root"`
	Jobs         int      `json:"jobs"`
	JobsWhenBusy int      `json:"jobs_when_busy"`
	// PushFrom is a directory of repositories on this machine. den-tool pushes
	// the commit from there to SourceRoot on a worker that cannot fetch it.
	PushFrom string `json:"push_from"`
	// MinFreeGiB replaces the lanes' min_free_gib on a worker with a small build
	// volume. That worker deletes its checkouts, kept caches included, when a
	// lane would start with less than this free.
	MinFreeGiB    int      `json:"min_free_gib"`
	MaxGPUPercent *float64 `json:"max_gpu_percent"`
	// Lanes names the only lanes this worker takes, as REPO/LANE. No other
	// repository is ever pushed to it. Unset, it takes every lane.
	Lanes []string `json:"lanes"`
}

type buildRepository struct {
	Origin string   `json:"origin"`
	Keep   []string `json:"keep"`
	// KeepMaxGiB is what the kept directories may take together. A lane that
	// finds more deletes them and builds from cold. 0 sets no limit.
	KeepMaxGiB int                  `json:"keep_max_gib"`
	Lanes      map[string]buildLane `json:"lanes"`
}

type buildLane struct {
	Command    []string          `json:"command"`
	Toolchains []string          `json:"toolchains"`
	Env        map[string]string `json:"env"`
	MinFreeGiB int               `json:"min_free_gib"`
	OS         string            `json:"os"`
}

func loadBuildConfig(filename string) (buildConfig, error) {
	var config buildConfig
	file, err := os.Open(filename)
	if err != nil {
		return config, fmt.Errorf("open build config: %w", err)
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&config); err != nil {
		return config, fmt.Errorf("parse build config %s: %w", filename, err)
	}
	if err := config.validate(); err != nil {
		return config, fmt.Errorf("build config %s: %w", filename, err)
	}
	return config, nil
}

func (c buildConfig) validate() error {
	if c.ProbeTimeoutSeconds <= 0 || len(c.Hosts) == 0 || len(c.Repositories) == 0 {
		return fmt.Errorf("probe_timeout_seconds, hosts and repositories are required")
	}
	if c.QueuePollSeconds < 0 {
		return fmt.Errorf("queue_poll_seconds must be positive when set")
	}
	hosts := make(map[string]bool)
	for _, host := range c.Hosts {
		if host.ID == "" || hosts[host.ID] || len(host.SSH) == 0 || !path.IsAbs(host.BuildRoot) || host.SourceRoot == "" || host.Jobs <= 0 {
			return fmt.Errorf("host %q needs a unique ID, SSH arguments, a source root, an absolute build root and positive jobs", host.ID)
		}
		hosts[host.ID] = true
		if host.JobsWhenBusy < 0 || host.JobsWhenBusy > host.Jobs {
			return fmt.Errorf("host %s: jobs_when_busy must be between 0 and jobs", host.ID)
		}
		if host.PushFrom != "" && (!path.IsAbs(host.PushFrom) || !path.IsAbs(host.SourceRoot)) {
			return fmt.Errorf("host %s: push_from needs an absolute path, and an absolute source_root on the worker", host.ID)
		}
		if host.MinFreeGiB < 0 {
			return fmt.Errorf("host %s: min_free_gib must be positive when set", host.ID)
		}
		if host.Lanes != nil && len(host.Lanes) == 0 {
			return fmt.Errorf("host %s: lanes must name at least one lane when set", host.ID)
		}
		for _, name := range host.Lanes {
			repo, lane, _ := strings.Cut(name, "/")
			if _, ok := c.Repositories[repo].Lanes[lane]; !ok {
				return fmt.Errorf("host %s: unknown lane %q", host.ID, name)
			}
		}
		if limit := host.MaxGPUPercent; limit != nil && (*limit < 0 || *limit > 100) {
			return fmt.Errorf("host %s: max_gpu_percent must be between 0 and 100", host.ID)
		}
	}
	repoName := regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)
	cachePath := regexp.MustCompile(`^[a-zA-Z0-9._-]+(/[a-zA-Z0-9._-]+)*$`)
	for name, repository := range c.Repositories {
		if !repoName.MatchString(name) || len(repository.Lanes) == 0 {
			return fmt.Errorf("repository %q needs a directory name and at least one headless lane", name)
		}
		// Keep paths are literal checkout-relative cache directories. Wildcards
		// in a git clean exclusion could preserve stale source between runs.
		for _, cache := range repository.Keep {
			if !cachePath.MatchString(cache) || path.Clean(cache) != cache || cache == "." || cache == ".." || strings.HasPrefix(cache, "../") {
				return fmt.Errorf("repository %s: invalid cache directory %q", name, cache)
			}
		}
		if repository.KeepMaxGiB < 0 || repository.KeepMaxGiB > 0 && len(repository.Keep) == 0 {
			return fmt.Errorf("repository %s: keep_max_gib needs directories in keep and must not be negative", name)
		}
		for lane, settings := range repository.Lanes {
			if len(settings.Command) == 0 || settings.Command[0] == "" || settings.MinFreeGiB <= 0 {
				return fmt.Errorf("%s/%s needs a command and positive min_free_gib", name, lane)
			}
			for _, toolchain := range settings.Toolchains {
				if c.Toolchains[toolchain] == "" {
					return fmt.Errorf("%s/%s: unknown toolchain %q", name, lane, toolchain)
				}
			}
		}
	}
	return nil
}

func (c buildConfig) queuePollInterval() time.Duration {
	if c.QueuePollSeconds > 0 {
		return time.Duration(c.QueuePollSeconds) * time.Second
	}
	return defaultBuildQueuePoll
}
