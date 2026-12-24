package bridge

import (
	"database/sql"

	"github.com/Gooder24/matrix-microsoft/internal/py"
)

// What Karchi reads in Teams itself → his receipt in the room. The chat list each poll already asks for says how far
// he read every chat (`viewpoint.lastMessageReadDateTime`), so this asks Microsoft for nothing more, and after an
// outage the first poll catches up.

// readThere takes the chat list of a poll, once the chats that moved are in their rooms.
func (t *Teams) readThere(account string, chats []py.Obj) {
	for _, info := range chats {
		at := isoMS(py.Dict(info.Get("viewpoint")).Get("lastMessageReadDateTime"))
		if at <= 0 { // never read: 0001-01-01
			continue
		}
		room, event, err := t.reachedThere(account, py.Str(info.Get("id")), at)
		if err != nil {
			t.b.log("teams: read there", kindOf(err))
			continue
		}
		if event == "" {
			continue
		}
		if done, _ := t.kvGet("there:" + room); done == event {
			continue
		}
		// One older than what the homeserver has is refused by it: a read chat never comes back unread.
		if _, err := t.b.matrix("POST", "/rooms/"+q(room)+"/receipt/m.read/"+q(event), py.Obj{}, t.b.cfg.Admin); err != nil {
			t.b.log("teams: read there", kindOf(err)) // the next poll tries again
			continue
		}
		if err := t.kvSet("there:"+room, event); err != nil {
			t.b.log("teams: read there", kindOf(err))
		}
	}
}

// reachedThere is the last event of the newest bridged message of a chat created at or before `at` (a chat message's id
// is its creation time in ms). When that covers the newest message of someone else, Teams already knows the chat is
// read, so the receipt coming back from the homeserver is not told to it (markRead).
func (t *Teams) reachedThere(account, chat string, at int64) (room, event string, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var msg string
	err = t.db.QueryRow(`SELECT m.room, m.msg, m.event FROM chats c JOIN messages m ON m.room = c.room
		WHERE c.account = ? AND c.chat = ? AND CAST(m.msg AS INTEGER) BETWEEN 1 AND ?
		ORDER BY CAST(m.msg AS INTEGER) DESC LIMIT 1`, account, chat, at).Scan(&room, &msg, &event)
	if err == sql.ErrNoRows {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	// Its files come after its text.
	var last string
	if t.db.QueryRow("SELECT event FROM parts WHERE room = ? AND msg = ? ORDER BY rowid DESC LIMIT 1", room, msg).Scan(&last) == nil {
		event = last
	}
	var raw string
	if t.db.QueryRow("SELECT value FROM kv WHERE key = ?", "incoming:"+room).Scan(&raw) == nil {
		v, _ := loads([]byte(raw))
		newest := py.Dict(v)
		if ts := int64(num(orDefault(newest.Get("ts"), int64(0)))); ts > 0 && ts <= at {
			if _, err := t.db.Exec("INSERT OR REPLACE INTO kv VALUES (?, ?)", "marked:"+room, py.Str(newest.Get("event"))); err != nil {
				return "", "", err
			}
		}
	}
	return room, event, nil
}
