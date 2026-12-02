package bridge

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sort"

	"github.com/Gooder24/matrix-microsoft/internal/py"
)

func (b *Bridge) featuresFile() string { return filepath.Join(b.cfg.StateDir, "features.json") }

// featuresOff: no file, everything on; a file that cannot be read, everything off, so nothing turned off comes back by
// itself.
func (b *Bridge) featuresOff() map[string]bool {
	raw, err := os.ReadFile(b.featuresFile())
	if errors.Is(err, os.ErrNotExist) {
		return map[string]bool{}
	}
	var list []any
	ok := err == nil
	if ok {
		v, err := loads(raw)
		o, isObj := v.(py.Obj)
		list, ok = o.Get("off").([]any)
		ok = ok && err == nil && isObj
		for _, i := range list {
			if _, s := i.(string); !s {
				ok = false
			}
		}
	}
	out := map[string]bool{}
	if !ok {
		b.log("features.json cannot be read; every optional feature counts as off until Settings saves a choice")
		for _, c := range choices {
			out[c.id] = true
		}
		return out
	}
	for _, c := range choices {
		for _, i := range list {
			if i == c.id {
				out[c.id] = true
			}
		}
	}
	return out
}

func known(id string) bool {
	for _, c := range choices {
		if c.id == id {
			return true
		}
	}
	return false
}

func invalid(msg string) *ApiError { return apiErr(400, "SK.KARCHI.INVALID_INPUT", msg) }

// setFeatures: {"changes": {id: on}} changes only those (two windows never undo each other); {"off": [ids]} sets the
// whole list.
func (b *Bridge) setFeatures(body py.Obj) error {
	changes, isChanges := body.Get("changes").(py.Obj)
	var off []string
	if isChanges {
		if len(changes) == 0 {
			return invalid("Takú funkciu Weft nepozná.")
		}
		for _, c := range changes {
			if !known(c.K) {
				return invalid("Takú funkciu Weft nepozná.")
			}
		}
		for _, c := range changes {
			if _, ok := c.V.(bool); !ok {
				return invalid("Pri každej funkcii pošli true alebo false.")
			}
		}
	} else {
		list, ok := body.Get("off").([]any)
		for _, i := range list {
			s, isStr := i.(string)
			ok = ok && isStr
			off = append(off, s)
		}
		if !ok {
			return invalid("Pošli zoznam vypnutých funkcií.")
		}
		for _, i := range off {
			if !known(i) {
				return invalid("Takú funkciu Weft nepozná.")
			}
		}
	}
	b.featuresMu.Lock()
	defer b.featuresMu.Unlock()
	if isChanges {
		now := b.featuresOff()
		off = nil
		for _, c := range changes {
			if !c.V.(bool) {
				off = append(off, c.K)
			}
		}
		for i := range now {
			if !changes.Has(i) {
				off = append(off, i)
			}
		}
	}
	seen := map[string]bool{}
	sorted := []any{}
	for _, i := range off {
		if !seen[i] {
			seen[i] = true
			sorted = append(sorted, i)
		}
	}
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].(string) < sorted[j].(string) })
	id := make([]byte, 16)
	_, _ = rand.Read(id)
	tmp := filepath.Join(b.cfg.StateDir, "features.json."+hex.EncodeToString(id)+".tmp")
	if err := os.WriteFile(tmp, py.Marshal(py.Obj{{K: "off", V: sorted}}), 0o666); err != nil {
		return err
	}
	return os.Rename(tmp, b.featuresFile())
}

// allowed are these scopes without the ones of features turned off.
func (b *Bridge) allowed(scopes []string) []string {
	turnedOff := b.featuresOff()
	off := map[string]bool{}
	for _, c := range choices {
		if turnedOff[c.id] {
			for _, s := range c.scopes {
				off[g+s] = true
			}
		}
	}
	out := []string{}
	for _, s := range scopes {
		if !off[s] {
			out = append(out, s)
		}
	}
	return out
}

func (b *Bridge) featureOn(feature string) bool { return !b.featuresOff()[feature] }

// choicesView is what Settings shows.
func (b *Bridge) choicesView() []any {
	off := b.featuresOff()
	out := []any{}
	for _, c := range choices {
		out = append(out, py.Obj{{K: "id", V: c.id}, {K: "name", V: c.name}, {K: "on", V: !off[c.id]}, {K: "admin", V: c.admin},
			{K: "work", V: c.work}})
	}
	return out
}
