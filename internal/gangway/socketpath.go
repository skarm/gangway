package gangway

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// A filesystem address needs a trailing NUL in sun_path.
const maxSocketPathBytes = len(syscall.RawSockaddrUnix{}.Path) - 1

// maxPathComponents budgets both symlink hops and path depth while resolving.
const maxPathComponents = 255

// validateSocketPathSyntax checks a socket path without consulting the
// filesystem. Parent components may contain symlinks or "..".
func validateSocketPathSyntax(path string) error {
	if !filepath.IsAbs(path) {
		return configErrorf("socket path must be absolute: %q", path)
	}
	if strings.IndexByte(path, 0) >= 0 {
		return configErrorf("socket path must not contain NUL: %q", path)
	}
	// A rename can publish a longer name even though no Go client can dial it.
	if len(path) > maxSocketPathBytes {
		return configErrorf("socket path exceeds %d bytes: %q", maxSocketPathBytes, path)
	}
	// A trailing separator or dot component always names a directory,
	// even if it does not exist yet. No Unix socket can be dialed there.
	switch path[strings.LastIndexByte(path, filepath.Separator)+1:] {
	case "", ".", "..":
		return configErrorf("socket path must name a socket, not a directory: %q", path)
	}
	return nil
}

// validatePathSyntax rejects socket paths that cannot be right whatever the
// filesystem holds. It is the part of ValidatePaths that needs no I/O, so the
// command line can run it while the answer is still a usage error, before a
// logger or a socket exists.
func validatePathSyntax(listenPath, dockerPath string) error {
	for _, path := range []string{listenPath, dockerPath} {
		if err := validateSocketPathSyntax(path); err != nil {
			return err
		}
	}

	// Compared as written. Cleaning them first would rewrite "dir/link/.." into
	// "dir" without knowing what the link points at, which is the mistake
	// resolvePath exists to avoid: two paths that differ only in a ".." can name
	// two different sockets. Every alias beyond an identical spelling needs the
	// filesystem, and ValidatePaths is where it is caught.
	if listenPath == dockerPath {
		return configErrorf("listen socket and Docker socket must be different paths")
	}

	return nil
}

// ValidatePaths rejects configurations where the listen socket and the Docker
// socket are, or could become, the same file. Serving on the Docker socket
// would replace the daemon's own endpoint.
//
// A verdict that can never change — a relative path, two names for one socket,
// a docker-socket path that is not a socket — is a ConfigError, and exits 2. A
// path that could not be resolved or inspected is not: the filesystem may look
// different on the next start, so it stays a runtime failure.
func ValidatePaths(listenPath, dockerPath string) error {
	if err := validatePathSyntax(listenPath, dockerPath); err != nil {
		return err
	}

	listenResolved, err := resolvePath(listenPath)
	if err != nil {
		return err
	}

	dockerResolved, err := resolvePath(dockerPath)
	if err != nil {
		return err
	}

	if listenResolved == dockerResolved {
		return configErrorf("listen socket and Docker socket must be different paths")
	}
	// Neither socket can be a directory containing the other. If the daemon
	// is not running yet, Listen would otherwise create its socket path as a
	// directory, or publish a socket in a parent the daemon needs to traverse.
	separator := string(filepath.Separator)
	if strings.HasPrefix(listenResolved, dockerResolved+separator) || strings.HasPrefix(dockerResolved, listenResolved+separator) {
		return configErrorf("neither socket path may contain the other")
	}

	lockResolved, err := resolvePath(listenPath + lockSuffix)
	if err != nil {
		return err
	}
	// The lock survives shutdown. Occupying the daemon's path with it would
	// prevent Docker from starting even after the proxy has stopped.
	if dockerResolved == lockResolved || strings.HasPrefix(dockerResolved, lockResolved+separator) {
		return configErrorf("Docker socket path conflicts with the listen socket lock")
	}

	listenInfo, listenErr := os.Stat(listenPath)
	dockerInfo, dockerErr := os.Stat(dockerPath)
	if dockerErr != nil && !errors.Is(dockerErr, os.ErrNotExist) {
		return fmt.Errorf("inspect Docker socket: %w", dockerErr)
	}

	if dockerErr == nil {
		if dockerInfo.Mode()&os.ModeSocket == 0 {
			return configErrorf("docker socket is not a Unix socket: %q", dockerPath)
		}
		// Distinct names can still be one inode; a hard link would otherwise
		// pass the comparison above.
		if listenErr == nil && os.SameFile(listenInfo, dockerInfo) {
			return configErrorf("listen socket and Docker socket refer to the same file")
		}
	}

	return nil
}

// resolvePath expands existing symlinks in an absolute path, including in the
// parents of a socket that does not exist yet. filepath.EvalSymlinks cannot be
// used here because it requires the whole path to exist.
//
// Components are applied from the root outwards and ".." is resolved against
// the prefix already expanded, which is the order the kernel reads a path in.
// Cleaning the path up front instead would remove ".." lexically and rewrite
// "dir/link/.." into "dir", naming a directory the path never referred to: a
// listen socket spelled that way could still land on the Docker socket.
func resolvePath(path string) (string, error) {
	root := string(filepath.Separator)
	resolved := root
	pending := pathComponents(path)

	// One budget for depth and symlink hops together, since expanding a link
	// puts its target's components back in the queue.
	for budget := maxPathComponents; len(pending) > 0; budget-- {
		if budget == 0 {
			return "", errors.New("too many symlinks or path components in socket path")
		}

		name, rest := pending[0], pending[1:]
		pending = rest

		switch name {
		case ".":
			continue
		case "..":
			resolved = filepath.Dir(resolved)
			continue
		}

		next := filepath.Join(resolved, name)

		info, err := os.Lstat(next)
		switch {
		case errors.Is(err, os.ErrNotExist):
			// There is nothing to expand below a component that does not exist
			// yet, but the components after it still apply to it.
			resolved = next
		case err != nil:
			return "", fmt.Errorf("resolve socket path %q: %w", next, err)
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(next)
			if err != nil {
				return "", fmt.Errorf("resolve socket path %q: %w", next, err)
			}
			// A relative target is read from the directory holding the link,
			// which is what resolved already names.
			if filepath.IsAbs(target) {
				resolved = root
			}

			pending = append(pathComponents(target), rest...)
		default:
			resolved = next
		}
	}

	return resolved, nil
}

// pathComponents splits path into the names resolvePath applies one at a time,
// dropping the empty strings that leading, trailing and repeated separators
// produce.
func pathComponents(path string) []string {
	parts := strings.Split(path, string(filepath.Separator))
	components := make([]string, 0, len(parts))

	for _, part := range parts {
		if part != "" {
			components = append(components, part)
		}
	}

	return components
}
