// matrix-microsoft is Outlook and Teams for Weft: Microsoft sign-in, Outlook mail into Weft's archive and out through
// Graph, Teams chats as Matrix rooms through an appservice (127.0.0.1:$PORT, 29330).
//
// The environment is the Python bridge's: ADMIN_MXID, REGISTRATION and DOUBLEPUPPET (required), HOMESERVER, STATE_DIR,
// PORT, ARCHIVE_DB, ARCHIVE_FETCH_TOKEN_FILE, ARCHIVE_MEDIA_DIR, GRAPH_URL and MS_LOGIN_URL (for tests), POLL_SECONDS,
// MAIL_SECONDS, CHECK_SECONDS, RETRY_SECONDS, FIRST_DAYS, ADOPT_RETRY_SECONDS, HISTORY_GAP_SECONDS, READ_GAP_SECONDS,
// READ_PACE_SECONDS.
package main

import (
	"fmt"
	"os"

	"github.com/Gooder24/matrix-microsoft/internal/bridge"
)

func fail(err error) {
	fmt.Fprintln(os.Stderr, "matrix-microsoft:", err)
	os.Exit(1)
}

func main() {
	if len(os.Args) > 1 && os.Args[1] != "serve" {
		fail(fmt.Errorf("unknown command %q (serve)", os.Args[1]))
	}
	cfg, err := bridge.Load()
	if err != nil {
		fail(err)
	}
	b, err := bridge.New(cfg)
	if err != nil {
		fail(err)
	}
	fail(b.Serve())
}
