// Package paths says where ownserve keeps its state on this machine.
package paths

import (
	"os"
	"path/filepath"
)

var Home = func() string {
	// No home directory is fine for `ownserve relay run` under systemd, which never uses it.
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".ownserve")
}()

func SockPath() string { return filepath.Join(Home, "ownserve.sock") }

func StatePath() string { return filepath.Join(Home, "state.json") }

func AppDir(name string) string { return filepath.Join(Home, "apps", name) }

func Exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
