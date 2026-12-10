package shellguard

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// BwrapArgv builds a Bubblewrap invocation with all namespaces unshared, including the network.
// allowNet fails closed: --share-net would join the host network namespace and reach loopback
// services such as the admin API, so network egress waits for an egress proxy (not in v0.0.2).
//
// BwrapArgv builds a Bubblewrap invocation for argv validated by Check.
// The caller must keep workDir and its parents stable until Bubblewrap mounts it.
func BwrapArgv(argv []string, workDir string, allowNet bool) ([]string, error) {
	if len(argv) == 0 || !bareName(argv[0]) {
		return nil, errors.New("sandbox requires a bare executable name")
	}
	for _, arg := range argv {
		if strings.ContainsRune(arg, 0) {
			return nil, errors.New("sandbox argument contains a NUL byte")
		}
	}
	if allowNet {
		return nil, errors.New("exec network egress needs the egress proxy; not supported in v0.0.2")
	}
	if err := validateWorkDir(workDir); err != nil {
		return nil, err
	}

	// sandbox.Command binds caller paths at their original locations and
	// fixes the working directory at /tmp. This launcher maps workDir to /work.
	args := []string{"/usr/bin/bwrap", "--unshare-all"}
	args = append(args, "--die-with-parent", "--new-session", "--clearenv", "--cap-drop", "ALL",
		"--setenv", "PATH", "/usr/bin:/bin", "--ro-bind", "/usr", "/usr")
	for _, path := range []string{"/bin", "/lib", "/lib64", "/etc/ld.so.cache"} {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return nil, err
		}
		args = append(args, "--ro-bind", path, path)
	}
	args = append(args, "--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp",
		"--bind", workDir, "/work", "--chdir", "/work", "--")
	return append(args, argv...), nil
}

func validateWorkDir(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
		return errors.New("sandbox work directory must be an absolute, clean, non-root path")
	}
	// Walk from the root so Lstat never follows a symlink in a parent path.
	dir := "/"
	for _, component := range strings.Split(path[1:], "/") {
		dir = filepath.Join(dir, component)
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() {
			return errors.New("sandbox work directory must exist without symlinks")
		}
	}
	return nil
}
