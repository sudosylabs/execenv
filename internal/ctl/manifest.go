package ctl

import (
	"bufio"
	"bytes"
	"cmp"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/sudosylabs/execenv/isolated"
)

const (
	checksumName   = "SHA256SUMS"
	manifestPinEnv = "EXECENV_MANIFEST_SHA256"
)

func (o Options) manifestPin() string {
	return cmp.Or(o.ManifestSHA256, os.Getenv(manifestPinEnv))
}

func (o Options) fetchChecksums(base string) (map[string]string, error) {
	raw, err := fetchBytes(base + "/" + checksumName)
	if err != nil {
		return nil, err
	}
	if pin := o.manifestPin(); pin != "" && !strings.EqualFold(pin, fmt.Sprintf("%x", sha256.Sum256(raw))) {
		return nil, wrap("release", errors.New("SHA256SUMS does not match the independent manifest pin"))
	}
	return parseChecksums(raw)
}

func parseChecksums(raw []byte) (map[string]string, error) {
	out := make(map[string]string)
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 || !isolated.ValidDigest(fields[0]) || fields[1] != filepath.Base(fields[1]) || fields[1] == "." || fields[1] == ".." || out[fields[1]] != "" {
			return nil, wrap("release", errors.New("invalid or duplicate checksum entry"))
		}
		out[fields[1]] = strings.ToLower(fields[0])
	}
	return out, wrap("release", sc.Err())
}

func (o Options) fetchIndex(base string, sums map[string]string) (Index, error) {
	pin := o.manifestPin()
	if sums == nil && pin != "" {
		var err error
		sums, err = o.fetchChecksums(base)
		if err != nil {
			return Index{}, err
		}
	}
	raw, err := fetchBytes(base + "/index.json")
	if err != nil {
		return Index{}, err
	}
	// Older unpinned release fixtures can lack the index checksum. A
	// pinned channel must authenticate the catalog before following it.
	if want := sums["index.json"]; (pin != "" || want != "") && want != fmt.Sprintf("%x", sha256.Sum256(raw)) {
		return Index{}, wrap("release", errors.New("index.json missing from SHA256SUMS or checksum mismatch"))
	}
	return parseIndex(raw)
}
