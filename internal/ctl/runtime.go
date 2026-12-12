package ctl

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/sudosylabs/execenv/internal/hostplatform"
)

const (
	runtimeVersion        = "v1.17.0"
	minimumRuntimeVersion = "v1.16.2"
)

type runtimePair struct {
	runtime, supervisor string
}

type runtimeArtifact struct {
	arch, archive, runtime, supervisor, legacyRuntime, legacySupervisor string
}

// Archive digests are published with the upstream release. The binary
// digests identify both the verified staged pair and the old installer output.
var runtimeArtifacts = map[string]runtimeArtifact{
	"amd64": {
		arch:             "x86_64",
		archive:          "06094a1108ae9e82aa4c23a775aa92758f53f1175d422270d9d6162cb9ade558",
		runtime:          "99ad0f5cd0514a88aad0e9ae8cfdb3cc3b4ab9d190e1194602406c786b5de7a5",
		supervisor:       "65ef226e96f0ceda55ba643f445801ef2cc0ea667ef67cad8ac4f406c9c8434f",
		legacyRuntime:    "2fd0171309af7e24cf8dafc8a6f921c1434c49b5f9349bb996b7ed0a4deb8aa7",
		legacySupervisor: "1f3a0c1fe86212d0001819bfe0819071c01208b3ccc9398c3b3bc1b84cf21edd",
	},
	"arm64": {
		arch:             "aarch64",
		archive:          "e351ebe4f7a16b5873bbd51005d2e6767103cff4d5ebc829df2d3f95a93e2256",
		runtime:          "fe726e0b43c04363ac07e358be4dee982c3947c65ed3ae10c770fef5e1cd756c",
		supervisor:       "4d8d2dd4dfc1d47932b2bd261479181dd0c54f0a2f32714421a7e7f9f07ddec8",
		legacyRuntime:    "71ca0733576579a75cef268a8fd0ae0629b761b9844559c611f144132ac6038a",
		legacySupervisor: "7db39d34991ccdd8d12aacab384b1dcbe35e79c27823e4e4d33725d4b504edd7",
	},
}

var binaryVersion = regexp.MustCompile(`\bv[0-9]+\.[0-9]+\.[0-9]+(?:[-+][[:alnum:].-]+)?\b`)

func (o Options) prepareRuntime(runtimePath, supervisorPath string) (runtimePair, error) {
	artifact, ok := runtimeArtifacts[runtime.GOARCH]
	if !ok {
		return runtimePair{}, fmt.Errorf("unsupported runtime architecture %s", runtime.GOARCH)
	}
	if runtimePath == "" && supervisorPath == "" {
		runtimePath, supervisorPath = o.runtimePath(), o.supervisorPath()
		if !fileExists(runtimePath) && !fileExists(supervisorPath) {
			runtimePath, _ = hostplatform.LookBinary("", runtimeName)
			supervisorPath, _ = hostplatform.LookBinary("", supervisorName)
		}
	}
	if runtimePath != "" || supervisorPath != "" {
		if found, err := hostplatform.LookBinary(runtimePath, runtimeName); err == nil {
			runtimePath = found
		}
		if found, err := hostplatform.LookBinary(supervisorPath, supervisorName); err == nil {
			supervisorPath = found
		}
	}
	current := runtimePair{runtime: runtimePath, supervisor: supervisorPath}
	if fileMatches(runtimePath, artifact.runtime) && fileMatches(supervisorPath, artifact.supervisor) &&
		executable(runtimePath) && executable(supervisorPath) {
		return current, nil
	}
	legacy := runtimePath == o.runtimePath() && supervisorPath == o.supervisorPath() &&
		fileMatches(runtimePath, artifact.legacyRuntime) && fileMatches(supervisorPath, artifact.legacySupervisor)
	missing := runtimePath == "" && supervisorPath == "" ||
		runtimePath == o.runtimePath() && supervisorPath == o.supervisorPath() &&
			!fileExists(runtimePath) && !fileExists(supervisorPath)
	if !legacy && !missing {
		if err := checkExternalRuntime(current); err != nil {
			return runtimePair{}, err
		}
		return current, nil
	}
	dir := filepath.Join(o.binDir(), "execenv-runtime-"+runtimeVersion)
	next := pairIn(dir)
	if next.matches(artifact) {
		return next, nil
	}
	if o.NoFetch {
		return runtimePair{}, fmt.Errorf("offline bootstrap needs a matching runtime and supervisor pair at %s or newer", minimumRuntimeVersion)
	}
	if err := stageRuntime(o.binDir(), dir, artifact); err != nil {
		return runtimePair{}, err
	}
	return next, nil
}

func checkExternalRuntime(pair runtimePair) error {
	version := func(path string) string {
		if !executable(path) {
			return ""
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, path, "--version").Output()
		if err != nil {
			return ""
		}
		return binaryVersion.FindString(string(out))
	}
	fc, jailer := version(pair.runtime), version(pair.supervisor)
	if fc != jailer || !isPatchedVersion(fc) {
		return fmt.Errorf("external runtime %q and supervisor %q must be matching stable versions at %s or newer (found %q and %q); update both with your package manager and drain the host before restarting",
			pair.runtime, pair.supervisor, minimumRuntimeVersion, fc, jailer)
	}
	return nil
}

func isPatchedVersion(version string) bool {
	core, _, _ := strings.Cut(version, "+")
	if strings.Contains(core, "-") {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(core, "v"), ".")
	if len(parts) != 3 {
		return false
	}
	minimum := [3]int{1, 16, 2}
	for i, part := range parts {
		num, err := strconv.Atoi(part)
		if err != nil {
			return false
		}
		if num != minimum[i] {
			return num > minimum[i]
		}
	}
	return true
}

func pairIn(dir string) runtimePair {
	return runtimePair{runtime: filepath.Join(dir, runtimeName), supervisor: filepath.Join(dir, supervisorName)}
}

func (p runtimePair) matches(a runtimeArtifact) bool {
	return executable(p.runtime) && executable(p.supervisor) && fileMatches(p.runtime, a.runtime) && fileMatches(p.supervisor, a.supervisor)
}

var runtimeArchiveBase = "https://github.com/firecracker-microvm/firecracker/releases/download"

func stageRuntime(binDir, dest string, artifact runtimeArtifact) error {
	stage, err := os.MkdirTemp(binDir, ".runtime-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	suffix := runtimeVersion + "-" + artifact.arch
	name := "firecracker-" + suffix + ".tgz"
	archive := filepath.Join(stage, name)
	if err := fetchURL(runtimeArchiveBase+"/"+runtimeVersion+"/"+name, archive); err != nil {
		return err
	}
	if err := verifyChecksum(archive, artifact.archive); err != nil {
		return err
	}
	dir := filepath.Join(stage, "pair")
	if err := os.Mkdir(dir, 0o755); err != nil {
		return err
	}
	if err := extractRuntime(archive, dir, suffix); err != nil {
		return err
	}
	if !pairIn(dir).matches(artifact) {
		return fmt.Errorf("staged runtime and supervisor do not match the release")
	}
	return os.Rename(dir, dest)
}

func extractRuntime(archive, dir, suffix string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	input, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer input.Close()
	t := tar.NewReader(input)
	for {
		h, err := t.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, name := range []string{runtimeName, supervisorName} {
			if h.Name != "release-"+suffix+"/"+name+"-"+suffix || h.Typeflag != tar.TypeReg {
				continue
			}
			out, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
			if err != nil {
				return err
			}
			_, err = io.Copy(out, t)
			if err := errors.Join(err, out.Close()); err != nil {
				return err
			}
		}
	}
}
