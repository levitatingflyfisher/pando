package pando

import (
	"encoding/json"
	"strings"
	"testing"
)

// A running server answers from the store as it is now: a message logged
// after the server started is found.
func TestTheMCPServerSeesMessagesLoggedAfterItStarted(t *testing.T) {
	data := t.TempDir()
	work := seedStore(t, data, "work", "the first line")
	c, err := OpenReadOnly(work)
	if err != nil {
		t.Fatal(err)
	}
	w, err := Open(ctx, Config{Dir: work})
	if err != nil {
		t.Fatal(err)
	}
	w.Append(ctx, KindUser, "a line logged later")
	w.Close()
	res := rpc(t, c, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"zoom","arguments":{"id":1,"n":1}}}`)
	if b, _ := json.Marshal(res[0]); !strings.Contains(string(b), "a line logged later") {
		t.Fatalf("the server did not see the new message: %s", b)
	}
}
