package bridge

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/mattn/go-sqlite3"
)

// Bridge is the running bridge: its settings, logins, sign-ins in progress and the Teams side.
type Bridge struct {
	cfg      *Config
	accounts *Accounts
	teams    *Teams

	asTok, hsTok, puppetTok, bot string
	seen                         seenTxns

	mu        sync.Mutex
	processes map[string]*signinProcess
	baseOnly  map[string]float64 // product -> when a sign-in that asked for more was refused or left unfinished

	featuresMu sync.Mutex
	mailWake   chan struct{}
	calendar   calendarTokens
	logMu      sync.Mutex
}

type signinProcess struct {
	created           float64
	verifier, product string
	extras            bool
}

// log is print(*args, file=sys.stderr): the journal's line.
func (b *Bridge) log(args ...any) {
	parts := make([]string, len(args))
	for i, a := range args {
		parts[i] = fmt.Sprint(a)
	}
	b.logMu.Lock()
	defer b.logMu.Unlock()
	fmt.Fprintln(os.Stderr, strings.Join(parts, " "))
}

func wake(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// New reads the appservice's tokens and the state (logins, teams.db); Serve starts it.
func New(cfg *Config) (*Bridge, error) {
	b := &Bridge{cfg: cfg, bot: "@teamsbot:" + cfg.ServerName, processes: map[string]*signinProcess{},
		baseOnly: map[string]float64{}, mailWake: make(chan struct{}, 1)}
	var err error
	if b.asTok, err = asToken(cfg.Registration, "as_token"); err != nil {
		return nil, err
	}
	if b.hsTok, err = asToken(cfg.Registration, "hs_token"); err != nil {
		return nil, err
	}
	if b.puppetTok, err = asToken(cfg.DoublePuppet, "as_token"); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return nil, err
	}
	b.accounts = b.newAccounts()
	if b.teams, err = newTeams(b); err != nil {
		return nil, err
	}
	return b, nil
}

// isSQLite is Python's sqlite3.Error: the database refused or could not be opened.
func isSQLite(err error) bool {
	var e sqlite3.Error
	return errors.As(err, &e)
}
