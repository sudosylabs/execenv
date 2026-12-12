package ctl

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sudosylabs/execenv"
)

var httpClient = &http.Client{Timeout: 30 * time.Minute}

const (
	githubReleaseDownload = "https://github.com/sudosylabs/execenv/releases/download"
	releaseURLEnv         = "EXECENV_RELEASE_URL"
)

func resolveReleaseURL(flag, env, tag string) (string, error) {
	if flag != "" {
		return strings.TrimRight(flag, "/"), nil
	}
	if env != "" {
		return strings.TrimRight(env, "/"), nil
	}
	if tag == "" || tag == "dev" {
		return "", wrap("release", fmt.Errorf("unstamped binary; pass --release-url or EXECENV_RELEASE_URL"))
	}
	return githubReleaseDownload + "/" + tag, nil
}

func (o Options) releaseBase() (string, error) {
	return resolveReleaseURL(o.ReleaseURL, os.Getenv(releaseURLEnv), execenv.Tag)
}

func fetchURL(url, dest string) error { return fetchTo(url, dest, nil) }

func fetchTo(url, dest string, budget *catalogBudget) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return wrap("fetch", err)
	}
	body, err := fetchAsset(url)
	if err != nil {
		return err
	}
	defer body.Close()
	file, err := os.CreateTemp(filepath.Dir(dest), ".download-")
	if err != nil {
		return wrap("fetch", err)
	}
	defer os.Remove(file.Name())
	_, err = io.Copy(catalogWriter{file, budget}, body)
	if err == nil {
		err = publishMode(file)
	}
	if err := errors.Join(err, file.Close()); err != nil {
		return wrap("fetch", err)
	}
	return wrap("fetch", os.Rename(file.Name(), dest))
}

// The daemon's sandbox opens disks as a separate user. Apply the intended
// permissions to the private staged inode even with a restrictive umask.
func publishMode(file *os.File) error {
	if err := file.Chmod(0o644); err != nil {
		return err
	}
	return file.Sync()
}

// Release asset URLs may include credentials and content-addressed names.
// Neither the URL nor server-supplied status text belongs in diagnostics.
func fetchAsset(url string) (io.ReadCloser, error) {
	resp, err := httpClient.Get(url)
	if err != nil {
		return nil, wrap("fetch", errors.New("release asset request failed"))
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, wrap("fetch", fmt.Errorf("release asset returned HTTP %d", resp.StatusCode))
	}
	return resp.Body, nil
}

func fetchBytes(url string) ([]byte, error) {
	body, err := fetchAsset(url)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	const maxMetadata = 16 << 20
	data, err := io.ReadAll(io.LimitReader(body, maxMetadata+1))
	if len(data) > maxMetadata {
		return nil, wrap("fetch", errors.New("release metadata is too large"))
	}
	return data, err
}
