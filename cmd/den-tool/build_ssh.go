package main

import (
	"context"
	_ "embed"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

//go:embed build_worker.sh
var buildWorkerScript string

func (job buildJob) remoteArgv(host buildHost, mode string, extra []string) []string {
	command := []string{"env"}
	for _, key := range slices.Sorted(maps.Keys(job.settings.Env)) {
		command = append(command, key+"="+job.settings.Env[key])
	}
	minFreeGiB, whenLow := job.settings.MinFreeGiB, "refuse"
	if host.MinFreeGiB > 0 {
		minFreeGiB, whenLow = host.MinFreeGiB, "clear"
	}
	source := job.sourceRepository(host)
	if mode == "probe" && host.PushFrom != "" {
		source = "" // The commit arrives after the probe, so it cannot look for it.
	}
	command = append(command, "bash", "-c", buildWorkerScript, "den-build", mode,
		host.BuildRoot, job.repo, source,
		job.ref, strconv.Itoa(host.Jobs), strconv.Itoa(minFreeGiB), whenLow, job.settings.OS)
	return append(sshArgv(append([]string{"-T"}, host.SSH...)), shellCommand(append(command, extra...)))
}

func (job buildJob) sourceRepository(host buildHost) string {
	return strings.TrimRight(host.SourceRoot, "/") + "/" + job.repo
}

// pushSource sends the commit to the worker's source repository, for a worker
// that has no access to this machine. A pre-push hook in the push_from
// repository can keep a commit off the worker.
func (job buildJob) pushSource(ctx context.Context, host buildHost) error {
	repository := job.sourceRepository(host)
	create := append(sshArgv(append([]string{"-T"}, host.SSH...)), shellCommand([]string{"git", "init", "-q", "--bare", repository}))
	if _, err := runProbeCommand(ctx, create, nil); err != nil {
		return fmt.Errorf("prepare %s on the worker: %w", repository, err)
	}
	options, destination := host.SSH[:len(host.SSH)-1], host.SSH[len(host.SSH)-1]
	push := []string{
		"env", "GIT_SSH_COMMAND=" + shellCommand(sshArgv(options)),
		"git", "-C", filepath.Join(host.PushFrom, job.repo), "push", "-q",
		destination + ":" + repository, job.ref + ":refs/den-build/" + job.ref,
	}
	if _, err := runProbeCommand(ctx, push, nil); err != nil {
		return fmt.Errorf("push commit %s to the worker: %w", job.ref, err)
	}
	return nil
}

func shellCommand(words []string) string {
	quoted := make([]string, len(words))
	for i, word := range words {
		quoted[i] = shellQuote(word)
	}
	return strings.Join(quoted, " ")
}
