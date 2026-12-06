package migratev1

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"syscall"

	"filippo.io/age"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/secrets"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

const (
	legacyKeysFile = "customer-keys.age"
	legacyYAMLFile = "agent.yaml"
	maxLegacyFile  = 1 << 20
)

// convertedFiles are top-level tenant files that UpgradeHome converts instead of copying.
var convertedFiles = map[string]bool{legacyYAMLFile: true, legacyKeysFile: true}

// readRegular reads a regular, non-symlink file of at most maxLegacyFile bytes.
func readRegular(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxLegacyFile {
		return nil, fmt.Errorf("%s: not a regular file of at most %d bytes", filepath.Base(path), maxLegacyFile)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxLegacyFile+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxLegacyFile {
		return nil, fmt.Errorf("%s: exceeds %d bytes", filepath.Base(path), maxLegacyFile)
	}
	return data, nil
}

// readLegacyKeys decrypts a tenant's legacy customer-keys.age with the legacy X25519
// identity and returns provider -> key value. A missing file is an empty result. Errors never
// carry key material.
func readLegacyKeys(srcDir, identityPath string) (map[string]string, error) {
	enc, err := readRegular(filepath.Join(srcDir, legacyKeysFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("legacy %s: %w", legacyKeysFile, err)
	}
	raw, err := readRegular(identityPath)
	if err != nil {
		return nil, fmt.Errorf("legacy customer key identity: %w", err)
	}
	ids, err := age.ParseIdentities(bytes.NewReader(raw))
	if err != nil || len(ids) != 1 {
		return nil, errors.New("legacy customer key identity: need exactly one age identity")
	}
	r, err := age.Decrypt(bytes.NewReader(enc), ids[0])
	if err != nil {
		return nil, fmt.Errorf("legacy %s: cannot decrypt with the legacy identity", legacyKeysFile)
	}
	plain, err := io.ReadAll(io.LimitReader(r, maxLegacyFile+1))
	if err != nil || len(plain) > maxLegacyFile {
		return nil, fmt.Errorf("legacy %s: cannot read", legacyKeysFile)
	}
	var doc map[string]struct {
		Value string `json:"value"`
	}
	if json.Unmarshal(plain, &doc) != nil || doc == nil {
		return nil, fmt.Errorf("legacy %s: invalid content", legacyKeysFile)
	}
	out := make(map[string]string, len(doc))
	for provider, k := range doc {
		out[provider] = k.Value
	}
	return out, nil
}

// writeNew creates path exclusively with mode 0600.
func writeNew(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Sync(), f.Close())
}

// convertTenantFiles converts one tenant's agent.yaml (into agent.yaml, runtime.yaml and the
// agent.v0.yaml.bak copy) and its legacy customer key vault (into secrets.age). srcDir is the
// legacy tenant directory, dstHome the new home whose tenant directory already exists.
func convertTenantFiles(ctx context.Context, srcDir string, dstHome config.Home, id core.TenantID, opts HomeOptions, rep *Report) (core.Tenant, error) {
	dstDir, err := dstHome.TenantDir(id)
	if err != nil {
		return core.Tenant{}, err
	}
	legacy, err := readRegular(filepath.Join(srcDir, legacyYAMLFile))
	if err != nil {
		return core.Tenant{}, fmt.Errorf("legacy agent.yaml: %w", err)
	}
	keys, err := readKeysFor(srcDir, opts)
	if err != nil {
		return core.Tenant{}, err
	}
	providers := make([]string, 0, len(keys))
	for p := range keys {
		providers = append(providers, p)
	}
	sort.Strings(providers)
	res, err := convertAgentConfigOpts(id, legacy, providers, convertOptions{
		Plan:             opts.Plans[id],
		DropProfiles:     opts.DropProfiles[id],
		EnableConsent:    opts.EnableConsent[id],
		ReplaceProviders: opts.ReplaceProviders,
	})
	if err != nil {
		return core.Tenant{}, err
	}
	if len(keys) > 0 {
		if opts.MasterKey == nil {
			return core.Tenant{}, errors.New("legacy customer keys need the master key (set WHOSQU_MASTER_KEY_FILE) to be re-encrypted")
		}
	}
	files := []struct {
		name string
		data []byte
	}{
		{"agent.v0.yaml.bak", legacy}, {"agent.yaml", res.agentYAML}, {"runtime.yaml", res.runtimeYAML},
	}
	if res.notice != "" {
		files = append(files, struct {
			name string
			data []byte
		}{noticeFileName, []byte(res.notice)})
	}
	for _, f := range files {
		if err := writeNew(filepath.Join(dstDir, f.name), f.data); err != nil {
			return core.Tenant{}, fmt.Errorf("write %s: %w", f.name, err)
		}
	}
	rep.Skipped = append(rep.Skipped, res.skipped...)
	rep.Converted = append(rep.Converted, "agent.yaml -> v1 agent.yaml + runtime.yaml (legacy kept as agent.v0.yaml.bak)")
	rep.Converted = append(rep.Converted, res.info...)
	if len(keys) == 0 {
		return res.tenant, nil
	}
	vaults, err := secrets.New(dstHome, opts.MasterKey)
	if err != nil {
		return core.Tenant{}, err
	}
	for _, p := range providers {
		if err := vaults.Set(ctx, id, keyRef(p), keys[p]); err != nil {
			return core.Tenant{}, fmt.Errorf("customer key %q: cannot store in the v1 vault: %w", p, err)
		}
	}
	refs, err := vaults.Refs(ctx, id)
	if err != nil {
		return core.Tenant{}, fmt.Errorf("verify v1 vault: %w", err)
	}
	have := map[string]bool{}
	for _, r := range refs {
		have[r] = true
	}
	for _, p := range providers {
		if !have[keyRef(p)] {
			return core.Tenant{}, fmt.Errorf("verify v1 vault: reference for provider %q is missing", p)
		}
	}
	rep.Converted = append(rep.Converted, fmt.Sprintf("%s -> secrets.age: %d customer keys re-encrypted (values not shown; set_at/verified metadata not carried)", legacyKeysFile, len(keys)))
	return res.tenant, nil
}

func readKeysFor(srcDir string, opts HomeOptions) (map[string]string, error) {
	if _, err := os.Lstat(filepath.Join(srcDir, legacyKeysFile)); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return readLegacyKeys(srcDir, opts.LegacyIdentity)
}
