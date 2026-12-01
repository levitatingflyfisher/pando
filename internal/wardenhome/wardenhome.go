// Package wardenhome is the home the warden, every transcript check, the public view's ~
// rewrite and the capture context trust: the password database's, never
// $HOME, which any process can set (security review O42 and distill-pointers
// reviews). It is pando.WardenHome, in a package small enough for the
// warden to link.
package wardenhome

import (
	"os"
	"os/user"
	"path/filepath"
	"strconv"
)

var home = lookup

// Home is the user's home from the password database, or "" when there
// is none, which passes nothing.
func Home() string { return home() }

// Swap points Home at f until the returned func restores it. For tests
// only: no environment variable can change the warden's home.
func Swap(f func() string) (restore func()) {
	was := home
	home = f
	return func() { home = was }
}

// lookup is the home of the user this process runs as, from the password
// database by its uid. user.LookupId, not user.Current: Current may fall
// back to $HOME when the uid has no entry, and LookupId fails closed
// (security review Low on O42).
func lookup() string {
	u, err := user.LookupId(strconv.Itoa(os.Getuid()))
	if err != nil || !filepath.IsAbs(u.HomeDir) {
		return ""
	}
	return u.HomeDir
}
