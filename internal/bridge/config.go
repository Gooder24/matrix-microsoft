// Package bridge is Weft's Outlook and Teams bridge: Microsoft sign-in, Outlook mail into Weft's archive and out
// through Graph, Teams chats as Matrix rooms through an appservice. It is the Python bridge (server/microsoft/bridge.py
// of Weft) in Go, with its HTTP API, state files, teams.db and archive rows unchanged.
package bridge

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Gooder24/matrix-microsoft/internal/py"
)

// Config is the environment the Python bridge read.
type Config struct {
	Homeserver, Admin, ServerName, StateDir, ArchiveDB, ArchiveTokenFile, ArchiveMedia string
	Graph, Login, Registration, DoublePuppet                                           string
	Port, ChannelSeconds                                                               int
	HistoryGap, ReadGap, ReadPace                                                      float64
	PollSeconds, MailSeconds, CheckSeconds, RetrySeconds, FirstDays, AdoptRetry        int
}

func env(name, def string) string {
	if v, ok := os.LookupEnv(name); ok {
		return v
	}
	return def
}

// envInt is int(os.environ.get(name, def)): Python's int() takes spaces around and _ between digits.
func envInt(name string, def int) (int, error) {
	v, ok := os.LookupEnv(name)
	if !ok {
		return def, nil
	}
	s := strings.ReplaceAll(py.Strip(v), "_", "")
	n, err := strconv.Atoi(strings.TrimPrefix(s, "+"))
	if err != nil || s == "" || strings.HasPrefix(s, "+-") {
		return 0, fmt.Errorf("ValueError: invalid literal for int() with base 10: %q", v)
	}
	return n, nil
}

func envFloat(name, def string) (float64, error) {
	v := env(name, def)
	f, ok := py.ParseFloat(v)
	if !ok {
		return 0, fmt.Errorf("ValueError: could not convert string to float: %q", v)
	}
	return f, nil
}

// Load reads the environment; ADMIN_MXID, REGISTRATION and DOUBLEPUPPET are required, as they were.
func Load() (*Config, error) {
	home, _ := os.UserHomeDir()
	c := &Config{}
	var ok bool
	if c.Admin, ok = os.LookupEnv("ADMIN_MXID"); !ok {
		return nil, fmt.Errorf("KeyError: 'ADMIN_MXID'")
	}
	_, server, found := strings.Cut(c.Admin, ":")
	if !found {
		return nil, fmt.Errorf("IndexError: ADMIN_MXID has no server")
	}
	c.ServerName = server
	c.Homeserver = env("HOMESERVER", "http://127.0.0.1:8008")
	exe, _ := os.Executable()
	c.StateDir = env("STATE_DIR", filepath.Join(filepath.Dir(exe), "state"))
	c.ArchiveDB = env("ARCHIVE_DB", filepath.Join(home, "matrix-spike/archive/archive.db"))
	c.ArchiveTokenFile = env("ARCHIVE_FETCH_TOKEN_FILE", filepath.Join(home, "matrix-spike/archive/bridge-token"))
	c.ArchiveMedia = env("ARCHIVE_MEDIA_DIR", filepath.Join(home, "matrix-spike/archive/media"))
	c.Graph = strings.TrimRight(env("GRAPH_URL", "https://graph.microsoft.com/v1.0"), "/")
	c.Login = strings.TrimRight(env("MS_LOGIN_URL", "https://login.microsoftonline.com"), "/")
	var err error
	for _, f := range []struct {
		p    *float64
		name string
		def  string
	}{{&c.HistoryGap, "HISTORY_GAP_SECONDS", "1"}, {&c.ReadGap, "READ_GAP_SECONDS", "5"}, {&c.ReadPace, "READ_PACE_SECONDS", "1"}} {
		if *f.p, err = envFloat(f.name, f.def); err != nil {
			return nil, err
		}
	}
	for _, f := range []struct {
		p    *int
		name string
		def  int
	}{{&c.PollSeconds, "POLL_SECONDS", 20}, {&c.MailSeconds, "MAIL_SECONDS", 30}, {&c.CheckSeconds, "CHECK_SECONDS", 30 * 60},
		{&c.RetrySeconds, "RETRY_SECONDS", 2 * 60}, {&c.FirstDays, "FIRST_DAYS", 14}, {&c.AdoptRetry, "ADOPT_RETRY_SECONDS", 3600},
		{&c.ChannelSeconds, "CHANNEL_SECONDS", 300}, {&c.Port, "PORT", 29330}} {
		if *f.p, err = envInt(f.name, f.def); err != nil {
			return nil, err
		}
	}
	if c.Registration, ok = os.LookupEnv("REGISTRATION"); !ok {
		return nil, fmt.Errorf("KeyError: 'REGISTRATION'")
	}
	if c.DoublePuppet, ok = os.LookupEnv("DOUBLEPUPPET"); !ok {
		return nil, fmt.Errorf("KeyError: 'DOUBLEPUPPET'")
	}
	return c, nil
}

const (
	redirectURI    = "http://localhost"
	transientLimit = 3
	firstMessages  = 20
	adoptPages     = 200
	mailFilesMax   = 20 * 1024 * 1024
	smallAttach    = 3 * 1024 * 1024
	fileMax        = 25 * 1024 * 1024
	maxBody        = 1024 * 1024
	archiveMediaMx = 50_000_000
	mark           = "sk.karchi.teams"
	consumers      = "9188040d-6c67-4c5b-b112-36a304b66dad"
	g              = "https://graph.microsoft.com/"
	stepID         = "sk.karchi.microsoft.signin"
	processTTL     = 15 * 60
	baseOnlySecs   = 3600
)

var needsKarchi = map[string]bool{"SK.KARCHI.BAD_CREDENTIALS": true, "SK.KARCHI.NO_CLIENT": true}

func gs(names ...string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = g + n
	}
	return out
}

type product struct {
	name, tenant, needs, what string
	scopes, extra             []string
}

var products = map[string]*product{
	"outlook": {name: "Outlook", tenant: "common", needs: "Mail.Send", what: "k pošte",
		scopes: append([]string{"offline_access", "openid", "profile", "email"}, gs("User.Read", "Mail.ReadWrite", "Mail.Send")...),
		extra:  gs("Calendars.ReadWrite", "Contacts.ReadWrite", "MailboxSettings.ReadWrite", "People.Read", "Tasks.ReadWrite")},
	"teams": {name: "Teams", tenant: "organizations", needs: "Chat.ReadWrite", what: "k chatom v Teams",
		scopes: append([]string{"offline_access", "openid", "profile", "email"}, gs("User.Read", "User.ReadBasic.All", "Chat.ReadWrite", "Files.ReadWrite.All")...),
		extra: gs("Calendars.ReadWrite", "OnlineMeetings.ReadWrite", "Presence.Read.All", "Presence.ReadWrite", "Team.ReadBasic.All",
			"Channel.ReadBasic.All", "ChannelMessage.Send", "People.Read")},
}

var productOrder = []string{"outlook", "teams"}

var (
	workOnly  = gs("Mail.ReadWrite.Shared", "Mail.Send.Shared", "Calendars.ReadWrite.Shared")
	adminOnly = gs("ChannelMessage.Read.All", "ChannelMember.Read.All", "TeamMember.Read.All", "ChatMember.ReadWrite",
		"OnlineMeetingTranscript.Read.All", "OnlineMeetingRecording.Read.All")
	userScopes, allScopes []string
)

// features are what each permission gives, in the words Settings and `weft ms-consent` use for a missing one.
var features = map[string]string{
	"Mail.ReadWrite": "pošta", "Mail.Send": "odosielanie pošty", "Chat.ReadWrite": "chaty", "Files.ReadWrite.All": "súbory",
	"User.ReadBasic.All": "ľudia z firmy", "User.Read": "tvoj profil", "Calendars.ReadWrite": "kalendár a stretnutia",
	"Contacts.ReadWrite": "kontakty", "MailboxSettings.ReadWrite": "automatická odpoveď a nastavenia schránky",
	"People.Read": "ľudia, s ktorými píšeš", "Tasks.ReadWrite": "úlohy (To Do)", "OnlineMeetings.ReadWrite": "Teams stretnutia",
	"Presence.Read.All": "kto je online", "Presence.ReadWrite": "tvoj stav v Teams", "Team.ReadBasic.All": "tímy",
	"Channel.ReadBasic.All": "kanály tímov", "ChannelMessage.Send": "písanie do kanálov", "Mail.ReadWrite.Shared": "zdieľané schránky",
	"Mail.Send.Shared": "odosielanie zo zdieľaných schránok", "Calendars.ReadWrite.Shared": "zdieľané kalendáre",
	"ChannelMessage.Read.All": "čítanie kanálov", "ChannelMember.Read.All": "ľudia v kanáloch", "TeamMember.Read.All": "ľudia v tímoch",
	"ChatMember.ReadWrite": "pridávanie ľudí do chatov", "OnlineMeetingTranscript.Read.All": "prepisy stretnutí",
	"OnlineMeetingRecording.Read.All": "nahrávky stretnutí",
}

type choice struct {
	id, name    string
	work, admin bool
	scopes      []string
}

// choices are what Karchi may leave out (Settings → Účty → Outlook or Teams, POST /features; state/features.json).
var choices = []choice{
	{id: "calendar", name: "kalendár a stretnutia", scopes: []string{"Calendars.ReadWrite", "OnlineMeetings.ReadWrite"}},
	{id: "contacts", name: "kontakty a ľudia, s ktorými píšeš", scopes: []string{"Contacts.ReadWrite", "People.Read"}},
	{id: "tasks", name: "úlohy (To Do)", scopes: []string{"Tasks.ReadWrite"}},
	{id: "mailbox", name: "automatická odpoveď a nastavenia schránky", scopes: []string{"MailboxSettings.ReadWrite"}},
	{id: "shared", name: "zdieľané schránky a kalendáre", work: true, scopes: []string{"Mail.ReadWrite.Shared", "Mail.Send.Shared", "Calendars.ReadWrite.Shared"}},
	{id: "presence", name: "kto je online a tvoj stav v Teams", scopes: []string{"Presence.Read.All", "Presence.ReadWrite"}},
	{id: "channels", name: "tímy, kanály a písanie do nich", scopes: []string{"Team.ReadBasic.All", "Channel.ReadBasic.All", "ChannelMessage.Send"}},
	{id: "channel_read", name: "čítanie kanálov a ľudia v tímoch", admin: true, scopes: []string{"ChannelMessage.Read.All", "ChannelMember.Read.All", "TeamMember.Read.All"}},
	{id: "chat_members", name: "pridávanie ľudí do chatov", admin: true, scopes: []string{"ChatMember.ReadWrite"}},
	{id: "recordings", name: "prepisy a nahrávky stretnutí", admin: true, scopes: []string{"OnlineMeetingTranscript.Read.All", "OnlineMeetingRecording.Read.All"}},
}

// unique keeps the first of each string, as list(dict.fromkeys(...)).
func unique(lists ...[]string) []string {
	seen := map[string]bool{}
	var out []string
	for _, l := range lists {
		for _, s := range l {
			if !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
		}
	}
	return out
}

func init() {
	var all [][]string
	for _, p := range productOrder {
		all = append(all, products[p].scopes, products[p].extra, workOnly)
	}
	userScopes = unique(all...)
	allScopes = append(append([]string{}, userScopes...), adminOnly...)
}

// Python's time: seconds as a float, milliseconds as int(time.time() * 1000).
func now() float64 { return float64(time.Now().UnixNano()) / 1e9 }

func nowMS() int64 { return int64(now() * 1000) }
