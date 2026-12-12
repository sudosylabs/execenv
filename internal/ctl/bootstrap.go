package ctl

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/sudosylabs/execenv/daemon"
	"github.com/sudosylabs/execenv/internal/hostplatform"
)

// Isolation device and supervisor process names as the probe looks them up.
// Public execenv types stay hypervisor-neutral; this operator tool cannot.
const (
	defaultDevice   = hostplatform.Device
	runtimeName     = "firecracker"
	supervisorName  = "jailer"
	defaultListen   = "0.0.0.0:8443"
	defaultPrefix   = "/usr/local"
	defaultSysconf  = "/etc/execenv"
	defaultState    = "/var/lib/execenv"
	hostConfigName  = "host.json"
	unitName        = "execenv.service"
	execenvName     = "execenv"
	networkNone     = "none"
	securityTLS     = "tls"
	securityLocal   = "insecure_local"
	adapterIsolated = "isolated"
	mkfsName        = "mkfs.ext4"
)

// Options is a headless bootstrap. Empty path fields use system defaults
// and typically need root. Prefix is for tests and non-root labs.
type Options struct {
	Prefix  string
	Sysconf string
	State   string
	Device  string
	Listen  string
	// Capacity overrides what bootstrap measures on the machine; zero
	// fields keep the measurement, or what an earlier bootstrap wrote.
	Capacity daemon.Resources
	Execenv  string
	Manager  string // Defaults to the running execenvctl binary.
	// Mkfs is the ext4 formatter for workspace disks. Empty looks it up on
	// PATH.
	Mkfs           string
	NoStart        bool
	NoFetch        bool
	Insecure       bool
	EnableTLS      bool
	ReleaseURL     string
	ManifestSHA256 string
	// Reload, if set, replaces the systemd reload after catalog changes.
	Reload func() error
	// Force allows catalog updates to restart a daemon with non-durable
	// grants. Release changes always require an empty host.
	Force bool
	// UnitActive, if set, replaces asking systemd whether the unit runs.
	UnitActive   func() bool
	checkDevice  func(string) error
	checkCgroups func() error
	catalogBytes int64
	readyTimeout time.Duration
	afterPublish func(string) error
}

// Defaults returns the system-wide install layout.
func Defaults() Options {
	return Options{
		Prefix:  defaultPrefix,
		Sysconf: defaultSysconf,
		State:   defaultState,
		Device:  defaultDevice,
		Listen:  defaultListen,
	}
}

func (o Options) resolved() Options {
	out := o
	if out.checkDevice == nil {
		out.checkDevice = hostplatform.CheckDevice
	}
	if out.checkCgroups == nil {
		out.checkCgroups = hostplatform.CheckCgroups
	}
	if out.Sysconf == "" {
		out.Sysconf = defaultSysconf
	}
	if out.Prefix == "" {
		out.Prefix = cmp.Or(out.managedPrefix(), defaultPrefix)
	}
	if out.State == "" {
		out.State = defaultState
		if doc, err := loadHost(out.configPath()); err == nil && doc.WorkDir != "" {
			out.State = filepath.Dir(doc.WorkDir)
		}
	}
	if out.Device == "" {
		out.Device = defaultDevice
	}
	if out.Listen == "" {
		out.Listen = defaultListen
		if out.Insecure {
			out.Listen = "127.0.0.1:8443"
		}
	}
	return out
}

func (o Options) binDir() string     { return filepath.Join(o.Prefix, "bin") }
func (o Options) configPath() string { return filepath.Join(o.Sysconf, hostConfigName) }
func (o Options) workDir() string    { return filepath.Join(o.State, "work") }
func (o Options) unitDir() string    { return filepath.Join(filepath.Dir(o.Sysconf), "systemd", "system") }
func (o Options) unitPath() string   { return filepath.Join(o.unitDir(), unitName) }
func (o Options) runtimePath() string {
	return filepath.Join(o.binDir(), runtimeName)
}
func (o Options) supervisorPath() string {
	return filepath.Join(o.binDir(), supervisorName)
}
func (o Options) execenvPath() string {
	return filepath.Join(o.binDir(), execenvName)
}

// Bootstrap turns an empty isolation host into a configured execenv daemon.
// It does not occupy grants and does not fetch catalog disks. A host with a
// missing isolation device fails closed; there is no weaker fallback.
func Bootstrap(opts Options, stdout io.Writer) (result error) {
	requestedState := opts.State
	existing, err := loadHost(filepath.Join(cmp.Or(opts.Sysconf, defaultSysconf), hostConfigName))
	first := errors.Is(err, os.ErrNotExist)
	if err != nil && !first {
		return err
	}
	opts.Listen = cmp.Or(opts.Listen, existing.Listen)
	opts.Device = cmp.Or(opts.Device, existing.Device)
	opts.Mkfs = cmp.Or(opts.Mkfs, existing.Mkfs)
	opts = opts.resolved()
	// Diagnose broken links before checking binaries through them. A missing
	// selector also makes a managed config look absent. Recheck under lock.
	if !first || opts.managedPrefix() != "" {
		if _, err := opts.installedRelease(); err != nil {
			return err
		}
	}
	if requestedState != "" && existing.WorkDir != "" && filepath.Dir(filepath.Clean(existing.WorkDir)) != filepath.Clean(requestedState) {
		return wrap("bootstrap", errors.New("changing --state requires draining and stopping the daemon, migrating its state and updating work_dir and operator_socket offline"))
	}
	if existing.Security == securityTLS && (!fileExists(existing.TLSCert) || !fileExists(existing.TLSKey)) {
		return wrap("bootstrap", errors.New("restore the existing TLS certificate and key before bootstrapping"))
	}
	if err := opts.checkDevice(opts.Device); err != nil {
		return fmt.Errorf("isolation device %s is not usable; this host cannot occupy grants (no container fallback): %w", opts.Device, err)
	}
	if err := opts.checkCgroups(); err != nil {
		return err
	}
	mkfs, err := findMkfs(opts)
	if err != nil {
		return err
	}
	var pair runtimePair
	if opts.NoFetch {
		pair, err = opts.prepareRuntime(existing.Runtime, existing.Supervisor)
		if err != nil {
			return err
		}
		if opts.Execenv == "" && !executable(opts.execenvPath()) {
			return fmt.Errorf("offline bootstrap needs an executable Linux amd64 daemon at %s or --execenv", opts.execenvPath())
		}
		src := cmp.Or(opts.Execenv, opts.execenvPath())
		if err := requireLinuxAMD64(src); err != nil {
			return fmt.Errorf("offline bootstrap requires a Linux amd64 daemon at %s: %w", src, err)
		}
	} else if opts.Execenv != "" {
		if err := requireLinuxAMD64(opts.Execenv); err != nil {
			return wrap("bootstrap", err)
		}
	}
	lock, err := opts.lockConfig()
	if err != nil {
		return wrap("bootstrap", fmt.Errorf("lock host configuration: %w", err))
	}
	defer lock.Close()
	if err := opts.requireIdle(); err != nil {
		return err
	}
	// The preflight must not write even a lock file on an unsuitable host.
	// Recheck the snapshot once only this manager can publish changes.
	current, err := loadHost(opts.configPath())
	if !reflect.DeepEqual(current, existing) || (err != nil && !(first && errors.Is(err, os.ErrNotExist))) {
		return wrap("bootstrap", errors.New("configuration changed during preflight, retry bootstrap"))
	}
	if !first {
		if _, err := opts.installedRelease(); err != nil {
			return err
		}
		if opts.Execenv != "" && !sameFile(opts.Execenv, opts.execenvPath()) {
			digest, err := fileSHA256(opts.Execenv)
			if err != nil || !fileMatches(opts.execenvPath(), digest) {
				return errors.New("use upgrade to replace a managed release")
			}
		}
		if err := requireLinuxAMD64(opts.execenvPath()); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(opts.binDir(), 0o755); err != nil {
		return wrap("bootstrap", err)
	}
	if err := os.MkdirAll(cmp.Or(existing.WorkDir, opts.workDir()), 0o700); err != nil {
		return wrap("bootstrap", err)
	}
	if err := os.MkdirAll(opts.Sysconf, 0o755); err != nil {
		return wrap("bootstrap", err)
	}
	if err := os.MkdirAll(opts.unitDir(), 0o755); err != nil {
		return wrap("bootstrap", err)
	}
	if !opts.NoFetch {
		pair, err = opts.prepareRuntime(existing.Runtime, existing.Supervisor)
		if err != nil {
			return err
		}
	}
	changed := !first && (existing.Runtime != pair.runtime || existing.Supervisor != pair.supervisor)
	active := false
	if changed {
		active, err = opts.runtimeActivation()
		if err != nil {
			return err
		}
	}
	if active && opts.NoStart {
		return fmt.Errorf("runtime replacement requires restarting the drained daemon; omit --no-start")
	}
	_, systemdErr := exec.LookPath("systemctl")
	starting := !opts.NoStart && systemdErr == nil && !opts.unitActive()
	var m *maintenance
	if changed || starting {
		m, _, err = opts.hold()
		if err != nil {
			return err
		}
		defer m.abort(&result)
		if changed {
			if err := opts.checkUpgrade(); err != nil {
				return wrap("bootstrap runtime", err)
			}
		}
	}
	if m != nil && !starting {
		m.Phase = hostplatform.Publishing
		if err := m.Save(opts.configPath()); err != nil {
			return err
		}
	}
	if err := writeHostConfig(opts, mkfs, pair, existing, first); err != nil {
		return err
	}
	rollbackActivation := func(err error) error {
		if changed {
			return errors.Join(err, daemon.Save(opts.configPath(), existing))
		}
		return err
	}
	if err := writeUnit(opts); err != nil {
		return rollbackActivation(err)
	}
	if starting {
		// A fresh unit cannot be restarted until its executable and
		// configuration exist and the unit file itself is durable.
		m.Phase = hostplatform.Publishing
		m.Restart = true
		m.Enable = true
		if err := m.Save(opts.configPath()); err != nil {
			return err
		}
	}
	if err := startUnit(opts); err != nil {
		return rollbackActivation(err)
	}
	if m != nil {
		if active {
			err = m.restart()
		} else if starting {
			err = m.waitReady()
		}
		if err != nil {
			return rollbackActivation(err)
		}
		if err := m.finish(); err != nil {
			return err
		}
	}
	if stdout != nil {
		fmt.Fprintln(stdout, "execenv installed")
		fmt.Fprintf(stdout, "config=%s\n", opts.configPath())
		fmt.Fprintf(stdout, "image=%s\n", imageSummary(opts))
		fmt.Fprintln(stdout, "device=ok")
		if !first && existing.Token == "" {
			fmt.Fprintln(stdout, "auth=client-certificate")
		} else {
			fmt.Fprintln(stdout, "token=written to config")
		}
		fmt.Fprintf(stdout, "hash=%s\n", hashSummary(opts))
		fmt.Fprintln(stdout, "ready=device+runtime+supervisor+mkfs")
	}
	return nil
}

// findMkfs locates the ext4 formatter every grant's workspace disk needs.
func findMkfs(opts Options) (string, error) {
	name := cmp.Or(opts.Mkfs, mkfsName)
	found, err := hostplatform.LookBinary(opts.Mkfs, mkfsName)
	if err != nil {
		return "", fmt.Errorf("%s is missing or not executable; workspace disks need %s (install e2fsprogs)", name, mkfsName)
	}
	return found, nil
}

func (opts Options) installInitial(doc daemon.Config) error {
	manager := opts.Manager
	if manager == "" {
		var err error
		manager, err = os.Executable()
		if err != nil {
			return err
		}
	}
	if err := opts.checkInitialPaths(manager); err != nil {
		return err
	}
	stage, err := opts.newRelease()
	if err != nil {
		return err
	}
	// Before publication the stage is disposable. Once the selector
	// rename starts, even a sync error may leave it in use.
	publishing := false
	defer func() {
		if !publishing {
			_ = os.RemoveAll(stage)
		}
	}()
	if err := installFile(manager, filepath.Join(stage, "execenvctl"), 0o755); err != nil {
		return err
	}
	if err := opts.installExecenv(filepath.Join(stage, execenvName)); err != nil {
		return err
	}
	if err := syncRelease(stage, doc); err != nil {
		return err
	}
	// A download can take some time. Check the destinations again before
	// publishing, including that existing binary bytes match the stage.
	if err := opts.checkInitialPaths(manager); err != nil {
		return err
	}
	for _, name := range upgradeNames {
		path := filepath.Join(opts.binDir(), name)
		if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
			sum, err := fileSHA256(filepath.Join(stage, name))
			if err != nil {
				return err
			}
			if !fileMatches(path, sum) {
				return fmt.Errorf("refusing to replace changed binary at %s", path)
			}
		}
	}
	publishing = true
	selector := filepath.Join(opts.releaseDir(), "current")
	if err := replaceLink(selector, filepath.Base(stage)); err != nil {
		return err
	}
	// Install the config link last. A retry can still finish a first install
	// interrupted while publishing either executable.
	for _, path := range opts.releasePaths() {
		if err := replaceLink(path, filepath.Join(selector, filepath.Base(path))); err != nil {
			return err
		}
	}
	return nil
}

// checkInitialPaths allows a first install to take over its own executable
// and the daemon being staged. A retry can also find links it installed
// before the final configuration link made the generation visible.
func (o Options) checkInitialPaths(manager string) error {
	selector := filepath.Join(o.releaseDir(), "current")
	current, err := o.selected("current")
	if err != nil {
		return fmt.Errorf("refusing to replace %s: %w", selector, err)
	}
	if current != "" {
		if _, owned := o.ownedDirectory(filepath.Join(o.releaseDir(), current)); !owned {
			return fmt.Errorf("refusing to replace unmanaged selector %s", selector)
		}
	}
	for _, path := range o.releasePaths() {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if path != o.configPath() && current != "" {
			if target, err := os.Readlink(path); err == nil && target == filepath.Join(selector, filepath.Base(path)) {
				continue
			}
		}
		if info.Mode().IsRegular() {
			switch path {
			case o.execenvPath():
				if executable(path) && (o.Execenv == "" || sameFile(o.Execenv, path)) {
					continue
				}
			case filepath.Join(o.binDir(), "execenvctl"):
				if sameFile(manager, path) {
					continue
				}
			}
		}
		return fmt.Errorf("refusing to replace unmanaged file at %s", path)
	}
	return nil
}

func (opts Options) installExecenv(dest string) error {
	existing := opts.execenvPath()
	if opts.NoFetch || (opts.Execenv != "" && !sameFile(opts.Execenv, existing)) {
		return installFile(cmp.Or(opts.Execenv, existing), dest, 0o755)
	}
	base, err := opts.releaseBase()
	if err != nil {
		return err
	}
	sums, err := opts.fetchChecksums(base)
	if err != nil {
		return err
	}
	want, ok := sums[execenvName]
	if !ok {
		return fmt.Errorf("%s missing from %s", execenvName, checksumName)
	}
	if executable(existing) {
		// Check the actual staged copy. A mismatch does not give us
		// ownership of the operator's file at the installation path.
		if err := installFile(existing, dest, 0o755); err != nil {
			return err
		}
		if err := verifyChecksum(dest, want); err != nil {
			return fmt.Errorf("refusing to replace %s: %w", existing, err)
		}
		return nil
	}
	return stageReleaseBinary(base, stagedFile{name: execenvName, tmp: dest, want: want})
}

func executable(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	return info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0
}

func writeHostConfig(opts Options, mkfs string, pair runtimePair, existing daemon.Config, first bool) error {
	token := existing.Token
	if first {
		var buf [32]byte
		if _, err := rand.Read(buf[:]); err != nil {
			return wrap("bootstrap", err)
		}
		token = hex.EncodeToString(buf[:])
	}
	security := securityTLS
	certPath := filepath.Join(opts.Sysconf, "tls.crt")
	keyPath := filepath.Join(opts.Sysconf, "tls.key")
	// Re-run must keep TLS files even if the operator passes --insecure.
	if existing.Security == securityTLS {
		certPath, keyPath = existing.TLSCert, existing.TLSKey
	} else if opts.Insecure || existing.Security == securityLocal && !opts.EnableTLS {
		security = securityLocal
		certPath = ""
		keyPath = ""
	} else {
		if err := ensureTLS(certPath, keyPath); err != nil {
			return err
		}
	}
	doc := existing
	doc.Listen = opts.Listen
	doc.Token = token
	doc.Security = security
	doc.TLSCert = certPath
	doc.TLSKey = keyPath
	doc.WorkDir = cmp.Or(existing.WorkDir, opts.workDir())
	doc.Mkfs = mkfs
	doc.Device = opts.Device
	doc.Runtime = pair.runtime
	doc.Supervisor = pair.supervisor
	doc.Capacity = capacityFor(opts, existing.Capacity)
	doc.OperatorSocket = cmp.Or(existing.OperatorSocket, opts.operatorSocket())
	if doc.Adapter == "" {
		doc.Adapter = adapterIsolated
	}
	if first {
		doc.Network = networkNone
		doc.Allow = nil
		return opts.installInitial(doc)
	}
	return daemon.Save(opts.configPath(), doc)
}

func imageSummary(opts Options) string {
	existing, err := loadHost(opts.configPath())
	if err != nil || len(existing.Images) == 0 {
		return "none"
	}
	return existing.Images[0].ID
}

func hashSummary(opts Options) string {
	existing, err := loadHost(opts.configPath())
	if err != nil || len(existing.Images) == 0 || existing.Images[0].Hash == "" {
		return "none"
	}
	return "written to config"
}

func writeUnit(opts Options) error {
	quote := func(arg string) string {
		return strconv.Quote(strings.ReplaceAll(arg, "%", "%%"))
	}
	body := "[Unit]\n" +
		"Description=execenv host\n" +
		"After=network-online.target\n" +
		"Wants=network-online.target\n" +
		"\n" +
		"[Service]\n" +
		"Type=simple\n" +
		"ExecStart=" + quote(":"+opts.execenvPath()) + " -config " + quote(opts.configPath()) + "\n" +
		"Restart=on-failure\n" +
		// Grants' machines outlive a restart of the daemon, which adopts
		// them again; stopping the unit stops only the daemon.
		"KillMode=process\n" +
		"NoNewPrivileges=true\n" +
		"\n" +
		"[Install]\n" +
		"WantedBy=multi-user.target\n"
	return wrap("bootstrap", writeAtomic(opts.unitPath(), []byte(body), 0o644))
}

func startUnit(opts Options) error {
	if opts.NoStart {
		return nil
	}
	if _, err := exec.LookPath("systemctl"); err != nil {
		return nil
	}
	if out, err := exec.Command("systemctl", "daemon-reload").CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl daemon-reload: %w", errTrim(out, err))
	}
	if out, err := exec.Command("systemctl", "enable", "--now", unitName).CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl enable: %w", errTrim(out, err))
	}
	return nil
}

func installFile(src, dest string, mode os.FileMode) error {
	if sameFile(src, dest) {
		return os.Chmod(dest, mode)
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return wrap("bootstrap", err)
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return wrap("bootstrap", err)
	}
	return wrap("bootstrap", writeAtomic(dest, data, mode))
}

func writeAtomic(dest string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(dest)
	tmp, err := os.CreateTemp(dir, ".install-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Chmod(mode)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	if err = os.Rename(tmp.Name(), dest); err != nil {
		return err
	}
	return hostplatform.SyncDir(dir)
}

func sameFile(a, b string) bool {
	ai, err := os.Stat(a)
	if err != nil {
		return false
	}
	bi, err := os.Stat(b)
	if err != nil {
		return false
	}
	return os.SameFile(ai, bi)
}

func wrap(op string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("execenvctl %s: %w", op, err)
}

func errTrim(out []byte, err error) error {
	msg := string(bytes.TrimSpace(out))
	if msg == "" {
		return err
	}
	return fmt.Errorf("%s", msg)
}
