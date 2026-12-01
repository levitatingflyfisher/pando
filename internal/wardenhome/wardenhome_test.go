package wardenhome

import (
	"os/user"
	"testing"
)

// The home comes from the password database; $HOME never moves it.
func TestTheHomeComesFromThePasswordDatabase(t *testing.T) {
	u, err := user.Current()
	if err != nil {
		t.Skip("no password entry for this user")
	}
	t.Setenv("HOME", t.TempDir())
	if got := Home(); got != u.HomeDir {
		t.Fatalf("home %q, the password database says %q", got, u.HomeDir)
	}
	restore := Swap(func() string { return "/x" })
	if Home() != "/x" {
		t.Fatal("Swap")
	}
	restore()
	if Home() != u.HomeDir {
		t.Fatal("restore")
	}
}
