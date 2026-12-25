# matrix-microsoft

Outlook and Teams for [Weft](https://github.com/Gooder24/weft): one binary that signs Microsoft accounts in through
Microsoft Graph, imports Outlook mail into Weft's archive and sends it, and bridges Teams chats into Matrix rooms. It
replaces Weft's Python Microsoft bridge (`server/microsoft/bridge.py`) and keeps everything that bridge had: the same
HTTP API, port, state files, appservice, ghosts and `teams.db`, so Weft and the stored logins do not notice the swap.

## Commands

    matrix-microsoft [serve]   the bridge: logins, Outlook import and sending, Teams rooms (127.0.0.1:$PORT, 29330)

The environment is the Python bridge's: `ADMIN_MXID`, `HOMESERVER`, `STATE_DIR`, `PORT`, `REGISTRATION` (the Teams
appservice's registration), `DOUBLEPUPPET`, `ARCHIVE_DB`, `ARCHIVE_FETCH_TOKEN_FILE`, `ARCHIVE_MEDIA_DIR`; `GRAPH_URL`,
`MS_LOGIN_URL` and the `*_SECONDS` timings are for tests.

## What it does

* **Sign-in:** on Microsoft's page through Microsoft Graph Command Line Tools, or an Entra app of your own in
  `STATE_DIR/microsoft-client.json`; you paste the `http://localhost` address it goes back to. A login keeps the app it
  was made with. A work sign-in asks at once for every feature left on (`STATE_DIR/features.json`); where users may not
  consent, `GET …/consent` gives the admin link for the whole organization.
* **Outlook:** all mail read-only into the archive (`archive:outlook:…`, new mail every 30 s; what is in Deleted Items,
  Junk or Recoverable Items goes into the archive's `mail_gone` every 10 minutes, so Weft's lists leave it out, and
  comes back once it is in the mailbox again; `outlook_gone` keeps what the sweep marked), sending through Graph,
  files up to 3 MiB inline and larger ones through upload sessions. `POST /outlook/_matrix/provision/v3/trash`
  `{"ids": [archive ids]}` moves named mails to Deleted Items (Weft's connectors ask for it once a mail is in one of
  their chats), `POST …/forward` `{"id": archive id, "to": addresses}` sends one on as Outlook's Forward does. Codes and sign-in links in Outlook mail are shown by matrix-gmail, which reads them from the archive.
* **Teams:** one-to-one, group and meeting chats as rooms of the appservice (ghosts `@teams_<Entra id>`, polled every
  20 s): text, mentions, photos, files, replies, edits, deletions and reactions both ways, ended calls as call rows,
  and the user's reading as Teams' „seen“, but only once they reached the newest message of someone else that Teams has.
  What they read in Teams itself becomes their receipt in the room, up to that message (`teams_seen.go`): the chat list of
  each poll says it (`viewpoint`), so nothing more is asked of Microsoft.
  Older history pages through `GET /history` for Weft's archive.
* **Channels of teams**, only those turned on (`GET`/`POST …/channels`): a room each, a post as a message and its replies
  as answers to it. An answer goes under its post, any other message is a new post; files go to the channel's folder.
  Read every 5 minutes (`CHANNEL_SECONDS`) and when Weft opens one (`{"op": "look"}`). Weft's consent lets it neither
  change nor delete what was written there.
* **A mail's files:** the archive gets where each one is, not the file (`message_media` with `outlook-attachment/…`);
  `GET /attachment?uri=` (the archive's token) gives one when it is opened. Mail imported before that gets them once, a
  page a pass.
* **Calendar** (Outlook and Teams share it): `GET …/calendar?from=&to=` reads every calendar of each account live, also
  those shared with it, a series as its occurrences; `POST …/calendar` creates, changes and deletes events and answers
  invitations. Nothing is stored. It needs `Calendars.ReadWrite` (and `.Shared` for the shared ones); without consent the
  account says so with the admin's link and is read by itself once it has it. `POST …/schedule` says when other people
  are busy (times only), `GET /busy` (the archive's token) when the user is, for Weft's booking links.
* **People, tasks, status:** `GET …/people?q=` finds an address in contacts, people the user writes with and the
  directory; `GET`/`POST …/tasks` reads and changes Microsoft To Do; `GET …/presence?ids=` tells who is available, and
  `POST …/presence` sets the user's own status (with a session of Weft's own for 4 hours, as Teams shows a chosen
  status only while one exists).

## Behaving like Python

`internal/py` carries the pieces of Python the bridge's behaviour depended on: JSON with Python's key order and
spacing, `re` patterns translated to a backtracking engine with Python's Unicode classes, `str.lower`, `html.unescape`
and `urllib.parse`. The tests hold Python's own answers as data.

## Checks

    export GOFLAGS=-tags=sqlite_fts5   # the archive's full-text index; internal/bridge/fts5.go refuses a build without it
    go vet -composites=false ./... && staticcheck ./... && go test ./...

Weft's verification runs this binary and the Python bridge against the same fake Microsoft, homeserver
and archive and compares every answer.

## License

AGPL-3.0, like Weft.
