package engine

import (
	"fmt"
	"log"
	"strings"
)

// SeedNote marks the revisions written from the ENGINE_BOTS variable.
const SeedNote = "ENGINE_BOTS"

// SeedLine is one bot of the ENGINE_BOTS variable: "<name> <kind> key=value …".
type SeedLine struct {
	Name, Kind string
	Set        map[string]string
	Err        error
}

// ParseSeed reads ENGINE_BOTS: one bot per line or per ';'; '#' starts a comment.
func ParseSeed(text string) []SeedLine {
	var out []SeedLine
	for _, ln := range strings.FieldsFunc(text, func(r rune) bool { return r == '\n' || r == ';' }) {
		if i := strings.IndexByte(ln, '#'); i >= 0 {
			ln = ln[:i]
		}
		if strings.TrimSpace(ln) == "" {
			continue
		}
		words, set, err := ParseArgs(ln)
		l := SeedLine{Set: set, Err: err}
		if err == nil && len(words) != 2 {
			l.Err = fmt.Errorf("%q: нужно «имя вид ключ=значение…»", strings.TrimSpace(ln))
		}
		if len(words) > 0 {
			l.Name = strings.ToLower(words[0])
		}
		if len(words) > 1 {
			l.Kind = words[1]
		}
		out = append(out, l)
	}
	return out
}

// Seed applies ENGINE_BOTS after Start: a name that never existed is created; a bot created from the variable
// gets a new revision when its line now sets other values (an unchanged line is a no-op). A bot made or changed
// from Telegram, or retired with /delbot, is left alone: Telegram has the last word. A line removed from the
// variable does not retire its bot. It returns one human line per change or problem.
func (m *Manager) Seed(text string) []string {
	var report []string
	note := func(format string, a ...any) {
		msg := fmt.Sprintf(format, a...)
		log.Print("engine: ENGINE_BOTS: " + msg)
		report = append(report, msg)
	}
	seen := map[string]bool{}
	for _, l := range ParseSeed(text) {
		if l.Err != nil {
			note("пропущена строка: %v", l.Err)
			continue
		}
		if seen[l.Name] {
			note("%s указан дважды, взята первая строка", l.Name)
			continue
		}
		seen[l.Name] = true
		hist := m.reg.History(l.Name)
		cur, active := m.reg.Get(l.Name)
		switch {
		case len(hist) == 0:
			s, _, err := m.Create(CreateReq{Name: l.Name, Kind: l.Kind, Set: l.Set, Reason: SeedNote})
			if err != nil {
				note("%s не создан: %v", l.Name, err)
				continue
			}
			note("%s создан: %s · %s · капитал %s · r%d", s.Name, s.Kind, s.Mode, fmtMoney(s.Capital), s.Rev)
		case !active:
			// retired from Telegram: never brought back by the variable
		case cur.CreatedBy != 0:
			// changed from Telegram: the variable no longer manages it
		case cur.Kind != l.Kind:
			note("%s: вид %s в переменной, а бот — %s; вид не меняется, создай бота с другим именем", l.Name, l.Kind, cur.Kind)
		default:
			s, old, err := m.Create(CreateReq{Name: l.Name, From: l.Name, Set: l.Set, Edit: true, Reason: SeedNote})
			if err != nil {
				if err.Error() != errUnchanged {
					note("%s не изменён: %v", l.Name, err)
				}
				continue
			}
			note("%s: новая ревизия r%d (была r%d)", s.Name, s.Rev, old.Rev)
		}
	}
	return report
}
