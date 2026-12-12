package ctl

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/isolated"
)

// Index is the published catalog. Hash is SHA-256 of the shared kernel
// file followed by that image's rootfs. Empty Hash means the id is a
// recipe only and cannot be installed yet.
type Index struct {
	Kernel string       `json:"kernel"`
	Images []IndexImage `json:"images"`
}

// IndexImage is one published disk. Rootfs is the download name.
type IndexImage struct {
	kernelSum, rootfsSum string
	ID                   string      `json:"id"`
	Rootfs               string      `json:"rootfs,omitempty"`
	Parts                []IndexPart `json:"rootfs_parts,omitempty"`
	Hash                 string      `json:"hash"`
}

type IndexPart struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

const releaseAssetLimit = 2 << 30

func (img IndexImage) valid() bool {
	if (img.Rootfs == "") == (len(img.Parts) == 0) || !isolated.ValidDigest(img.Hash) {
		return false
	}
	seen := map[string]bool{}
	for _, part := range img.Parts {
		if part.Name == "." || part.Name == ".." || part.Name != filepath.Base(part.Name) ||
			seen[part.Name] || part.Size <= 0 || part.Size >= releaseAssetLimit || !isolated.ValidDigest(part.SHA256) {
			return false
		}
		seen[part.Name] = true
	}
	return true
}

func parseIndex(raw []byte) (Index, error) {
	var idx Index
	if err := json.Unmarshal(raw, &idx); err != nil {
		return Index{}, wrap("catalog", execenv.ErrInvalid)
	}
	if idx.Kernel == "" {
		idx.Kernel = "vmlinux"
	}
	return idx, nil
}

func (idx Index) lookup(id string) (IndexImage, error) {
	for _, img := range idx.Images {
		if img.ID == id {
			if !img.valid() {
				return IndexImage{}, wrap("catalog", execenv.ErrInvalid)
			}
			return img, nil
		}
	}
	return IndexImage{}, wrap("catalog", fmt.Errorf("%w: %s", execenv.ErrUnknownImage, id))
}

func (img IndexImage) fetchRootfs(base, dest string, budget *catalogBudget) (result error) {
	if len(img.Parts) == 0 {
		return fetchTo(base+"/"+url.PathEscape(filepath.Base(img.Rootfs)), dest, budget)
	}
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, out.Close()) }()
	for i, part := range img.Parts {
		if err := appendPart(base, catalogWriter{out, budget}, part); err != nil {
			return fmt.Errorf("catalog part %d: %w", i+1, err)
		}
	}
	return publishMode(out)
}

func appendPart(base string, out io.Writer, part IndexPart) error {
	body, err := fetchAsset(base + "/" + url.PathEscape(part.Name))
	if err != nil {
		return err
	}
	defer body.Close()
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, hash), io.LimitReader(body, part.Size+1))
	if err != nil {
		return err
	}
	if n != part.Size || hex.EncodeToString(hash.Sum(nil)) != part.SHA256 {
		return errors.New("failed size or digest verification")
	}
	return nil
}
