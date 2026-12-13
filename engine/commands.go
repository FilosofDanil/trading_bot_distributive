package engine

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Command is a Telegram command of the engine; Run returns the reply messages (HTML).
type Command struct {
	Name, EN, RU string
	Run          func(ctx context.Context, by int64, args string) []string
}

// Commands are the management commands (control adds them to its menu).
func (m *Manager) Commands() []Command {
	return []Command{
		{Name: "engine", EN: "Configurable bots: list", RU: "Настраиваемые боты: список",
			Run: func(_ context.Context, _ int64, _ string) []string { return m.cmdList() }},
		{Name: "kinds", EN: "Strategy kinds you can run", RU: "Виды стратегий, которые можно запустить",
			Run: func(_ context.Context, _ int64, _ string) []string { return m.cmdKinds() }},
		{Name: "kind", EN: "Parameters of a kind: /kind swing.bounce", RU: "Параметры вида: /kind swing.bounce",
			Run: func(_ context.Context, _ int64, a string) []string { return m.cmdKind(a) }},
		{Name: "newbot", EN: "New bot: /newbot <name> <kind> key=value…", RU: "Новый бот: /newbot <имя> <вид> ключ=значение…",
			Run: func(_ context.Context, by int64, a string) []string { return m.cmdNew(by, a) }},
		{Name: "clonebot", EN: "Copy a bot: /clonebot <from> <name> key=value…", RU: "Копия бота: /clonebot <откуда> <имя> ключ=значение…",
			Run: func(_ context.Context, by int64, a string) []string { return m.cmdClone(by, a) }},
		{Name: "editbot", EN: "Change a bot (new revision): /editbot <name> key=value…", RU: "Изменить бота (новая ревизия): /editbot <имя> ключ=значение…",
			Run: func(_ context.Context, by int64, a string) []string { return m.cmdEdit(by, a) }},
		{Name: "delbot", EN: "Retire a bot (history stays): /delbot <name> yes", RU: "Убрать бота (история остаётся): /delbot <имя> да",
			Run: func(_ context.Context, _ int64, a string) []string { return m.cmdDel(a) }},
		{Name: "botspec", EN: "Settings and revisions of a bot", RU: "Настройки и ревизии бота",
			Run: func(_ context.Context, _ int64, a string) []string { return m.cmdSpec(a) }},
	}
}

func (m *Manager) cmdList() []string {
	specs := m.reg.Active()
	if len(specs) == 0 {
		return []string{"🧩 Настраиваемых ботов пока нет.\n\nВиды: /kinds · создать: <code>/newbot sb1 swing.bounce capital=200</code>"}
	}
	st := map[string]Strategy{}
	for _, s := range m.Strategies() {
		st[s.ID] = s
	}
	lines := []string{"🧩 <b>Настраиваемые боты</b>", ""}
	for _, s := range specs {
		x := st[s.Name]
		icon := "🟢"
		switch {
		case x.State == "error":
			icon = "💥"
		case x.State == "busy":
			icon = "⏳"
		case x.Desired == "paused":
			icon = "⏸"
		}
		line := fmt.Sprintf("%s <b>%s</b> · %s · %s · r%d · %s → %s USDT (%+.2f)", icon, esc(s.Name), esc(s.Kind), s.Mode,
			s.Rev, fmtMoney(s.Capital), fmtMoney(x.Equity), x.Equity-s.Capital)
		if x.OpenPositions > 0 {
			line += fmt.Sprintf(" · поз. %d", x.OpenPositions)
		}
		if x.LastError != nil && *x.LastError != "" {
			line += "\n    ⚠️ " + esc(clip(*x.LastError, 160))
		}
		lines = append(lines, line)
	}
	lines = append(lines, "", "Карточка и кнопки: /bot &lt;имя&gt; · настройки: /botspec &lt;имя&gt; · отчёт: /report &lt;имя&gt;")
	return []string{strings.Join(lines, "\n")}
}

func (m *Manager) cmdKinds() []string {
	lines := []string{"📚 <b>Виды стратегий</b>", ""}
	for _, k := range m.Kinds() {
		modes := make([]string, len(k.Modes))
		for i, x := range k.Modes {
			modes[i] = string(x)
		}
		lines = append(lines, fmt.Sprintf("• <b>%s</b> — %s\n  режимы: %s · параметров: %d · v%s", esc(k.Name), esc(k.Title),
			strings.Join(modes, ", "), len(k.Params), esc(k.Version)))
	}
	lines = append(lines, "", "Параметры вида: <code>/kind swing.bounce</code>",
		"Создать: <code>/newbot sb.fast swing.bounce capital=300 pivot_k=6 notional=20</code>",
		"Общие настройки любого бота: mode=paper, capital=100, notify=closes|all|none")
	return []string{strings.Join(lines, "\n")}
}

func (m *Manager) cmdKind(a string) []string {
	name := strings.TrimSpace(a)
	k := m.kinds[name]
	if k == nil {
		return []string{fmt.Sprintf("Нет вида %q. Виды: %s", esc(name), esc(strings.Join(m.order, ", ")))}
	}
	head := fmt.Sprintf("📘 <b>%s</b> v%s — %s\n%s", esc(k.Name), esc(k.Version), esc(k.Title), esc(k.Help))
	lines := []string{head, "", "<b>Общие</b>"}
	for _, d := range commonDefs {
		lines = append(lines, paramLine(d))
	}
	groups := []struct{ key, title string }{{"", "Стратегия"}, {"risk", "Риск и размер"}, {"costs", "Издержки paper-симуляции"}}
	for _, g := range groups {
		var gl []string
		for _, d := range k.Params {
			if d.Group == g.key {
				gl = append(gl, paramLine(d))
			}
		}
		if len(gl) > 0 {
			lines = append(lines, "", "<b>"+g.title+"</b>")
			lines = append(lines, gl...)
		}
	}
	return chunk(lines, 3500)
}

func paramLine(d ParamDef) string {
	rng := ""
	switch d.Type {
	case Int, Float:
		if d.Min != 0 || d.Max != 0 {
			rng = fmt.Sprintf(" [%s…%s]", fmtNum(d.Min), fmtNum(d.Max))
		}
	case Enum:
		rng = " [" + strings.Join(d.Choices, "|") + "]"
	}
	return fmt.Sprintf("<code>%s=%s</code>%s — %s", esc(d.Key), esc(Format(d.Default)), esc(rng), esc(d.Help))
}

func (m *Manager) cmdNew(by int64, a string) []string {
	words, set, err := ParseArgs(a)
	if err != nil {
		return []string{"⚠️ " + esc(err.Error())}
	}
	if len(words) != 2 {
		return []string{"Формат: <code>/newbot &lt;имя&gt; &lt;вид&gt; ключ=значение…</code>\nНапример: <code>/newbot sb.wide swing.bounce capital=200 pivot_k=6</code>\nВиды: /kinds"}
	}
	s, _, err := m.Create(CreateReq{Name: words[0], Kind: words[1], Set: set, By: by})
	if err != nil {
		return []string{"⚠️ Бот не создан: " + esc(err.Error())}
	}
	return []string{created("🆕 Бот создан", s, m.kinds[s.Kind], nil)}
}

func (m *Manager) cmdClone(by int64, a string) []string {
	words, set, err := ParseArgs(a)
	if err != nil {
		return []string{"⚠️ " + esc(err.Error())}
	}
	if len(words) != 2 {
		return []string{"Формат: <code>/clonebot &lt;откуда&gt; &lt;новое имя&gt; ключ=значение…</code>"}
	}
	s, _, err := m.Create(CreateReq{Name: words[1], From: words[0], Set: set, By: by, Reason: "копия " + words[0]})
	if err != nil {
		return []string{"⚠️ Копия не создана: " + esc(err.Error())}
	}
	return []string{created("🧬 Копия создана из "+esc(words[0]), s, m.kinds[s.Kind], nil)}
}

func (m *Manager) cmdEdit(by int64, a string) []string {
	words, set, err := ParseArgs(a)
	if err != nil {
		return []string{"⚠️ " + esc(err.Error())}
	}
	if len(words) != 1 || len(set) == 0 {
		return []string{"Формат: <code>/editbot &lt;имя&gt; ключ=значение…</code>\nПравка = новая ревизия с чистой историей; старая остаётся в /botspec."}
	}
	s, old, err := m.Create(CreateReq{Name: words[0], From: words[0], Set: set, By: by, Edit: true, Reason: "правка"})
	if err != nil {
		return []string{"⚠️ Не изменён: " + esc(err.Error())}
	}
	return []string{created("✏️ Новая ревизия", s, m.kinds[s.Kind], old)}
}

func (m *Manager) cmdDel(a string) []string {
	words, _, _ := ParseArgs(a)
	if len(words) == 0 {
		return []string{"Формат: <code>/delbot &lt;имя&gt; да</code>"}
	}
	name := words[0]
	if _, ok := m.reg.Get(name); !ok {
		return []string{"Нет бота " + esc(name)}
	}
	if len(words) < 2 || !(strings.EqualFold(words[1], "да") || strings.EqualFold(words[1], "yes")) {
		return []string{fmt.Sprintf("Убрать бота <b>%s</b>? Его paper-позиции закроются по рынку, история останется в /botspec %s.\n"+
			"Подтверди: <code>/delbot %s да</code>", esc(name), esc(name), esc(name))}
	}
	s, err := m.Retire(name, "удалён командой /delbot")
	if err != nil {
		return []string{"⚠️ " + esc(err.Error())}
	}
	return []string{fmt.Sprintf("🗑 Бот <b>%s</b> (r%d) выведен из работы. История и файлы — в /data/engine/%s.r%d.",
		esc(s.Name), s.Rev, esc(s.Name), s.Rev)}
}

func (m *Manager) cmdSpec(a string) []string {
	name := strings.TrimSpace(a)
	hist := m.reg.History(name)
	if len(hist) == 0 {
		return []string{"Нет бота " + esc(name) + ". Список: /engine"}
	}
	cur := hist[len(hist)-1]
	for _, s := range hist {
		if s.Active() {
			cur = s
		}
	}
	k := m.kinds[cur.Kind]
	lines := []string{fmt.Sprintf("⚙️ <b>%s</b> · %s · %s · r%d (с %s)", esc(cur.Name), esc(cur.Kind), cur.Mode, cur.Rev,
		cur.Created.Format("02.01 15:04")),
		fmt.Sprintf("капитал %s USDT · уведомления %s · код v%s · hash %s", fmtMoney(cur.Capital), cur.Notify, esc(cur.Code), cur.Hash)}
	if !cur.Active() {
		lines = append(lines, "⛔ выведен: "+esc(cur.RetiredWhy))
	}
	if st, ok := m.Status(cur.Name); ok && st != "" {
		lines = append(lines, "⚠️ "+esc(st))
	}
	if k != nil {
		lines = append(lines, "", "<b>Параметры</b> (• — не по умолчанию)")
		for _, d := range k.Params {
			v := cur.Params[d.Key]
			mark := "  "
			if def, err := d.normalize(d.Default); err == nil && Format(def) != Format(v) {
				mark = "• "
			}
			lines = append(lines, fmt.Sprintf("%s<code>%s=%s</code>", mark, esc(d.Key), esc(Format(v))))
		}
	}
	if len(hist) > 1 {
		lines = append(lines, "", "<b>Ревизии</b>")
		for _, s := range hist {
			end := "активна"
			if s.Retired != nil {
				end = s.Retired.Format("02.01 15:04") + " — " + s.RetiredWhy
			}
			lines = append(lines, fmt.Sprintf("r%d · %s · %s → %s", s.Rev, s.Mode, s.Created.Format("02.01 15:04"), esc(end)))
		}
	}
	return chunk(lines, 3500)
}

// created describes a new revision (and what changed against old).
func created(title string, s Spec, k *Kind, old *Spec) string {
	lines := []string{fmt.Sprintf("%s: <b>%s</b> · %s · %s · капитал %s USDT · r%d", title, esc(s.Name), esc(s.Kind), s.Mode,
		fmtMoney(s.Capital), s.Rev)}
	if old != nil {
		var diff []string
		if old.Mode != s.Mode {
			diff = append(diff, fmt.Sprintf("mode %s → %s", old.Mode, s.Mode))
		}
		if old.Capital != s.Capital {
			diff = append(diff, fmt.Sprintf("capital %s → %s", fmtMoney(old.Capital), fmtMoney(s.Capital)))
		}
		if old.Notify != s.Notify {
			diff = append(diff, fmt.Sprintf("notify %s → %s", old.Notify, s.Notify))
		}
		keys := make([]string, 0, len(s.Params))
		for key := range s.Params {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			if Format(old.Params[key]) != Format(s.Params[key]) {
				diff = append(diff, fmt.Sprintf("%s %s → %s", key, Format(old.Params[key]), Format(s.Params[key])))
			}
		}
		lines = append(lines, "Изменено: "+esc(strings.Join(diff, "; ")),
			fmt.Sprintf("r%d выведена, её paper-позиции закрыты по рынку; история новой ревизии начинается с нуля.", old.Rev))
	} else if k != nil {
		var nd []string
		for _, d := range k.Params {
			if def, err := d.normalize(d.Default); err == nil && Format(def) != Format(s.Params[d.Key]) {
				nd = append(nd, d.Key+"="+Format(s.Params[d.Key]))
			}
		}
		if len(nd) > 0 {
			lines = append(lines, "Не по умолчанию: "+esc(strings.Join(nd, " ")))
		} else {
			lines = append(lines, "Все параметры по умолчанию.")
		}
	}
	lines = append(lines, fmt.Sprintf("Через минуту он появится в /bots. Карточка: /bot %s · настройки: /botspec %s",
		esc(s.Name), esc(s.Name)))
	return strings.Join(lines, "\n")
}

func chunk(lines []string, limit int) []string {
	var out []string
	cur := ""
	for _, l := range lines {
		if len(cur)+len(l)+1 > limit && cur != "" {
			out = append(out, cur)
			cur = ""
		}
		if cur != "" {
			cur += "\n"
		}
		cur += l
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func fmtMoney(f float64) string { return fmt.Sprintf("%.2f", f) }

// Since formats a duration for humans.
func Since(t time.Time) string {
	d := time.Since(t).Round(time.Minute)
	if d < time.Hour {
		return fmt.Sprintf("%d мин", int(d.Minutes()))
	}
	if d < 48*time.Hour {
		return fmt.Sprintf("%.0f ч", d.Hours())
	}
	return fmt.Sprintf("%.0f дн", d.Hours()/24)
}
