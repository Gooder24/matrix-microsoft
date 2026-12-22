package bridge

import (
	"strings"
	"sync"

	"github.com/Gooder24/matrix-microsoft/internal/py"
)

// Microsoft To Do, read and changed live like the calendar; nothing of it is stored:
//
//	GET  …/tasks   every account's lists with their open tasks
//	POST …/tasks   {"op": "create" | "update" | "delete", "product", "login", "list", "id", "task": {"title", "notes",
//	               "due": "2026-12-31" | null, "important", "done"}}

const taskPages = 5 // pages of 100 open tasks read of one list

func taskPath(list string) string { return "/me/todo/lists/" + q(list) + "/tasks" }

func (b *Bridge) tasks() (py.Obj, error) {
	if err := b.partOn("tasks"); err != nil {
		return nil, err
	}
	return b.eachMailbox("lists", b.readTasks), nil
}

func (b *Bridge) readTasks(a account) ([]any, error) {
	const gone = "Úloha medzitým zmizla."
	got, err := b.partCall(a.product, a.key, "tasks", gone, "GET", "/me/todo/lists?$top=100", nil, nil)
	if err != nil {
		return nil, err
	}
	lists := py.List(got.Get("value"))
	out := make([]any, len(lists))
	var wg sync.WaitGroup
	slots := make(chan struct{}, 3)
	for i, l := range lists {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			id, kind := py.Or(py.Get(l, "id")), py.Or(py.Get(l, "wellknownListName"))
			entry := py.Obj{{K: "id", V: id}, {K: "name", V: py.Or(py.Get(l, "displayName"))}, {K: "isDefault", V: kind == "defaultList"},
				{K: "flagged", V: kind == "flaggedEmails"}}
			tasks := []any{}
			url := taskPath(id) + "?$top=100&$filter=" + q("status ne 'completed'")
			for page := 0; url != "" && page < taskPages; page++ {
				v, err := b.partCall(a.product, a.key, "tasks", gone, "GET", url, nil, nil)
				if err != nil {
					entry = append(entry, py.KV{K: "error", V: err.Error()})
					tasks = []any{} // half a list would read as done tasks
					break
				}
				for _, t := range py.List(v.Get("value")) {
					tasks = append(tasks, taskOf(py.Dict(t)))
				}
				url = py.Or(v.Get("@odata.nextLink"))
				if url != "" && !strings.HasPrefix(url, b.cfg.Graph) {
					break
				}
			}
			out[i] = append(entry, py.KV{K: "tasks", V: tasks})
		}()
	}
	wg.Wait()
	return out, nil
}

// taskOf is one of Graph's tasks in Weft's words. A due day comes as a midnight, often of the person's own zone told in
// UTC, so Weft gets the moment and finds the day; told in another zone it is that zone's day already.
func taskOf(t py.Obj) py.Obj {
	due := py.Or(py.Get(t.Get("dueDateTime"), "dateTime"))
	if len(due) >= 19 && py.Or(py.Get(t.Get("dueDateTime"), "timeZone")) == "UTC" {
		due = due[:19] + "Z"
	} else {
		due = due[:min(10, len(due))]
	}
	steps, done := 0, 0
	for _, s := range py.List(t.Get("checklistItems")) {
		steps++
		if py.Get(s, "isChecked") == true {
			done++
		}
	}
	return py.Obj{{K: "id", V: t.Get("id")}, {K: "title", V: py.Or(t.Get("title"))}, {K: "notes", V: py.Runes(py.Strip(py.Or(py.Get(t.Get("body"), "content"))), 4000)},
		{K: "due", V: due}, {K: "important", V: t.Get("importance") == "high"}, {K: "done", V: t.Get("status") == "completed"},
		{K: "repeats", V: py.Truthy(t.Get("recurrence"))}, {K: "steps", V: int64(steps)}, {K: "stepsDone", V: int64(done)}}
}

var dayOnly = py.MustCompile(`\d{4}-\d{2}-\d{2}`, "")

func taskBody(t py.Obj, isNew bool) (py.Obj, error) {
	out := py.Obj{}
	if title, ok := t.Get("title").(string); ok || isNew {
		if title = py.Strip(title); title == "" {
			return nil, invalid("Úloha potrebuje názov.")
		}
		out = append(out, py.KV{K: "title", V: py.Runes(title, 255)})
	}
	if notes, ok := t.Get("notes").(string); ok {
		out = append(out, py.KV{K: "body", V: py.Obj{{K: "content", V: notes}, {K: "contentType", V: "text"}}})
	}
	if t.Has("due") {
		day, _ := t.Get("due").(string)
		var due any
		if day != "" {
			zone, _ := t.Get("zone").(string)
			if dayOnly.FullMatch(day) == nil || zoneName.FullMatch(zone) == nil {
				return nil, invalid("Termín je deň.")
			}
			due = py.Obj{{K: "dateTime", V: day + "T00:00:00"}, {K: "timeZone", V: zone}}
		}
		if due != nil || !isNew {
			out = append(out, py.KV{K: "dueDateTime", V: due})
		}
	}
	if on, ok := t.Get("important").(bool); ok {
		out = append(out, py.KV{K: "importance", V: map[bool]string{true: "high", false: "normal"}[on]})
	}
	if on, ok := t.Get("done").(bool); ok {
		out = append(out, py.KV{K: "status", V: map[bool]string{true: "completed", false: "notStarted"}[on]})
	}
	return out, nil
}

// taskOp is POST …/tasks.
func (b *Bridge) taskOp(body py.Obj) (py.Obj, error) {
	if err := b.partOn("tasks"); err != nil {
		return nil, err
	}
	a, err := b.mailboxOf(body)
	if err != nil {
		return nil, err
	}
	list, id, op := py.Or(body.Get("list")), py.Or(body.Get("id")), py.Or(body.Get("op"))
	if list == "" || op != "create" && id == "" {
		return nil, invalid("Chýba zoznam alebo úloha.")
	}
	method, url := "POST", taskPath(list)
	var send any
	switch op {
	case "create", "update":
		made, err := taskBody(py.Dict(body.Get("task")), op == "create")
		if err != nil {
			return nil, err
		}
		if len(made) == 0 {
			return py.Obj{}, nil
		}
		send = made
		if op == "update" {
			method, url = "PATCH", url+"/"+q(id)
		}
	case "delete":
		method, url = "DELETE", url+"/"+q(id)
	default:
		return nil, invalid("Toto úlohy nevedia.")
	}
	got, err := b.partCall(a.product, a.key, "tasks", "Úloha medzitým zmizla.", method, url, send, nil)
	if err != nil {
		return nil, err
	}
	b.log("tasks:", op)
	if op == "delete" {
		return py.Obj{}, nil
	}
	return py.Obj{{K: "task", V: taskOf(got)}}, nil
}
