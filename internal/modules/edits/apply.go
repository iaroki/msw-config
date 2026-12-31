package edits

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"msw/internal/modules"
	"msw/internal/modules/fsx"
	"msw/internal/resource"
	"msw/internal/state"
	"msw/internal/textedit"
)

func (m *Mod) record(rt *modules.Runtime, d *Data, text string, has bool, prev previous, backup bool) resource.Attrs {
	st := resource.Attrs{"kind": d.Kind, "format": string(d.Format), "scope": scopeOf(d.System), "previous_exists": prev.exists}
	for k, v := range map[string]string{"separator": d.Opts.Separator, "occurrence": d.Opts.Occurrence, "insert_before": d.Opts.InsertBefore, "comment": d.Opts.Comment, "on_change": d.OnChange} {
		if v != "" {
			st[k] = v
		}
	}
	if d.Opts.IgnoreCase {
		st["ignore_case"] = true
	}
	if d.Sensitive {
		st["sensitive"] = true
	}
	hmac := func(s string) string {
		if rt.Secrets == nil {
			return ""
		}
		h, _ := rt.Secrets.HMAC([]byte(s))
		return h
	}
	switch {
	case !has:
		st["absent"] = true
	case d.Sensitive:
		if h := hmac(text); h != "" {
			st["hmac"] = h
		}
	case d.Kind == KindBlock:
		st["sha256"] = fsx.SHA([]byte(normBody(text)))
	default:
		st["value"] = text
	}
	switch {
	case !prev.exists:
	case prev.hmac != "":
		st["previous_hmac"] = prev.hmac
		if prev.backup {
			st["previous_backup"] = true
		}
	case private(d):
		if h := hmac(prev.text); h != "" {
			st["previous_hmac"] = h
		}
		if backup {
			st["previous_backup"] = true
		}
	default:
		st["previous"] = prev.text
	}
	return st
}

// backupPath holds the previous value of a sensitive edit, outside the repo.
func backupPath(rt *modules.Runtime, a resource.Address) string {
	if rt.StateDir == "" || rt.StatePath == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(a.String()))
	return filepath.Join(rt.StateDir, "edits", state.Base(rt.StatePath), hex.EncodeToString(sum[:]))
}

func (m *Mod) changeData(rt *modules.Runtime, c *resource.Change) *Data {
	if c.Desired != nil {
		return c.Desired.Data.(*Data)
	}
	return fromState(rt, c.Addr, c.State)
}

func (m *Mod) Apply(ctx context.Context, rt *modules.Runtime, cs []*resource.Change) []resource.Result {
	res := make([]resource.Result, len(cs))
	var order []string
	groups := map[string][]int{}
	for i, c := range cs {
		switch c.Action {
		case resource.Adopt:
			res[i] = modules.OK(c, c.NewState)
			continue
		case resource.Forget:
			res[i] = modules.Forgotten(c)
			continue
		case resource.Noop:
			res[i] = modules.OK(c, c.State)
			continue
		}
		d := m.changeData(rt, c)
		if _, ok := groups[d.Path]; !ok {
			order = append(order, d.Path)
		}
		groups[d.Path] = append(groups[d.Path], i)
	}
	for _, p := range order {
		m.applyFile(ctx, rt, cs, groups[p], res)
	}
	return res
}

type pendingBackup struct {
	path string
	text string
}

// applyFile makes every change to one file in memory and writes it once.
func (m *Mod) applyFile(ctx context.Context, rt *modules.Runtime, cs []*resource.Change, idx []int, res []resource.Result) {
	first := m.changeData(rt, cs[idx[0]])
	failAll := func(err error) {
		for _, i := range idx {
			if res[i].Err == nil {
				res[i] = resource.Result{Addr: cs[i].Addr, Err: err, State: cs[i].State}
			}
		}
	}
	f, err := m.read(ctx, rt, first)
	if err != nil {
		failAll(err)
		return
	}
	if f.Blocked != "" {
		failAll(errors.New(f.Blocked))
		return
	}
	content := f.Content
	sensitive := false
	var backups []pendingBackup
	var drop []string
	modeAt := -1
	for _, i := range idx {
		c := cs[i]
		d := m.changeData(rt, c)
		fail := func(err error) { res[i] = resource.Result{Addr: c.Addr, Err: err, State: c.State} }
		if c.Action == resource.Delete {
			out, note, err := restore(rt, c.Addr, d, c.State, content)
			if err != nil {
				fail(err)
				continue
			}
			content = out
			res[i] = modules.Forgotten(c)
			if note != "" {
				res[i].Notes = []string{note}
			}
			if p := backupPath(rt, c.Addr); p != "" && c.State.Bool("previous_backup") {
				drop = append(drop, p)
			}
			continue
		}
		if d.Kind == KindMode {
			modeAt = i
			continue
		}
		before := current(d, &file{Exists: true, Content: content})
		if before.Err != nil {
			fail(before.Err)
			continue
		}
		out, err := change(d, content)
		if err != nil {
			fail(fmt.Errorf("%s: %w", d.Dest, err))
			continue
		}
		content = out
		after := current(d, &file{Exists: true, Content: content})
		prev, bk := previous{exists: before.Has, text: before.Text}, false
		if c.State != nil {
			prev = previousOf(c.State, nil)
			// A plaintext previous value moves to the backup when the edit turns private, so it can still be restored.
			if prev.exists && prev.hmac == "" && private(d) {
				if p := backupPath(rt, c.Addr); p != "" {
					backups = append(backups, pendingBackup{p, prev.text})
					bk = true
				}
			}
		} else if private(d) && before.Has {
			if p := backupPath(rt, c.Addr); p != "" {
				backups = append(backups, pendingBackup{p, before.Text})
				bk = true
			}
		}
		res[i] = modules.OK(c, m.record(rt, d, after.Text, after.Has, prev, bk))
		sensitive = sensitive || d.Sensitive
	}
	changed := !bytes.Equal(content, f.Content) || !f.Exists && len(content) > 0
	want, hasMode := fsx.ParseMode(first.Mode)
	if changed && !rt.Opts.DryRun {
		if err := writeBackups(backups); err != nil {
			failAll(err)
			return
		}
		mode := f.Mode
		if !f.Exists {
			mode = 0o644
			if sensitive {
				mode = 0o600
			}
		}
		if hasMode {
			mode = want
		}
		if first.System {
			owner, group := f.Owner, f.Group
			if !f.Exists || owner == "" {
				owner, group = "root", fsx.DefaultGroup(rt)
			}
			err = fsx.WriteSystem(ctx, rt, f.Path, content, mode, owner, group)
		} else {
			err = fsx.WriteAtomic(f.Path, content, mode)
		}
		if err != nil {
			failAll(err)
			return
		}
		for _, p := range drop {
			_ = os.Remove(p)
		}
		if sensitive && !hasMode && f.Exists && f.Mode&0o004 != 0 {
			rt.Notice("%s is world-readable and now holds a secret; set mode: \"0600\"", first.Dest)
		}
	}
	chmodded := false
	if modeAt >= 0 {
		c := cs[modeAt]
		d := m.changeData(rt, c)
		if !changed && f.Exists && f.Mode != want && !rt.Opts.DryRun {
			if first.System {
				err = fsx.Sudo(ctx, rt, "chmod", fsx.FmtMode(want), f.Path)
			} else {
				err = os.Chmod(f.Path, fsx.FileMode(want))
			}
			if err != nil {
				res[modeAt] = resource.Result{Addr: c.Addr, Err: err, State: c.State}
			}
			chmodded = err == nil
		}
		if res[modeAt].Err == nil {
			prev := previous{exists: true, text: fsx.FmtMode(f.Mode)}
			if c.State != nil {
				prev = previousOf(c.State, nil)
			}
			res[modeAt] = modules.OK(c, m.record(rt, d, fsx.FmtMode(want), true, prev, false))
		}
	}
	if (changed || chmodded) && first.OnChange != "" {
		rt.AddHandler(modules.Handler{Cmd: first.OnChange, Sudo: first.System, Source: cs[idx[0]].Addr})
	}
}

func writeBackups(bs []pendingBackup) error {
	for _, b := range bs {
		if err := os.MkdirAll(filepath.Dir(b.path), 0o700); err != nil {
			return err
		}
		if err := fsx.WriteAtomic(b.path, []byte(b.text), 0o600); err != nil {
			return err
		}
	}
	return nil
}

func change(d *Data, content []byte) ([]byte, error) {
	switch d.Kind {
	case KindKey, KindUnset:
		doc, err := textedit.Parse(d.Format, content, d.Opts)
		if err != nil {
			return nil, err
		}
		if d.Kind == KindKey {
			err = doc.Set(d.Key, d.Value)
		} else {
			err = doc.Unset(d.Key)
		}
		if err != nil {
			return nil, err
		}
		return doc.Bytes(), nil
	case KindBlock:
		return textedit.SetBlock(content, d.Name, d.Text, d.Opts), nil
	case KindLine:
		out, _, _ := textedit.EnsureLine(content, d.Text, nil)
		return out, nil
	case KindMatch:
		rx, err := regexp.Compile(d.Match)
		if err != nil {
			return nil, err
		}
		out, _, _ := textedit.EnsureLine(content, d.Text, rx)
		return out, nil
	}
	return content, nil
}

// restore puts back what the file held before msw changed it.
func restore(rt *modules.Runtime, a resource.Address, d *Data, st resource.Attrs, content []byte) ([]byte, string, error) {
	prev := previousOf(st, nil)
	text, note := prev.text, ""
	switch {
	case !prev.exists:
	case prev.backup:
		p := backupPath(rt, a)
		b, err := os.ReadFile(p)
		if p == "" || err != nil {
			prev.exists, note = false, "the previous value was not kept; removed instead"
		}
		text = string(b)
	case prev.hmac != "":
		prev.exists, note = false, "the previous value was not kept; removed instead"
	}
	switch d.Kind {
	case KindKey, KindUnset:
		doc, err := textedit.Parse(d.Format, content, d.Opts)
		if err != nil {
			return nil, "", err
		}
		if !prev.exists {
			err = doc.Unset(d.Key)
			for i := len(d.Key) - 1; err == nil && i > 0 && d.Format == textedit.JSON; i-- {
				if raw, ok := doc.Get(d.Key[:i]); !ok || raw != "{}" {
					break
				}
				err = doc.Unset(d.Key[:i])
			}
			if err == nil && d.Format == textedit.TOML && len(d.Key) > 1 {
				err = textedit.DropEmptyTable(doc, d.Key[:len(d.Key)-1])
			}
		} else {
			n, nerr := textedit.RawNode(d.Format, text)
			if nerr != nil {
				return nil, "", nerr
			}
			err = doc.Set(d.Key, n)
		}
		if err != nil {
			return nil, "", err
		}
		return doc.Bytes(), note, nil
	case KindBlock:
		if !prev.exists {
			return textedit.RemoveBlock(content, d.Name, d.Opts), note, nil
		}
		return textedit.SetBlock(content, d.Name, text, d.Opts), note, nil
	case KindLine:
		return textedit.RemoveLine(content, d.Text), note, nil
	case KindMatch:
		cur := st.String("value")
		if cur == "" {
			cur, _ = matchLine(content, d.Match)
		}
		if prev.exists {
			return textedit.RestoreLine(content, cur, text), note, nil
		}
		return textedit.RemoveLine(content, cur), note, nil
	}
	return content, note, nil
}
