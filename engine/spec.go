// Package engine runs any number of configurable bots in the trader process. A kind is a strategy model compiled
// into the binary (its parameters, their defaults and limits); a bot is an instance of a kind: name, kind, mode
// (paper | live), capital and the FULL parameter set, written once. Changing a bot creates a new revision under the
// same name with a clean history; deleting retires it (the history stays). See docs/engine.md.
package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Type of a parameter.
type Type string

const (
	Int     Type = "int"
	Float   Type = "float"
	Bool    Type = "bool"
	Enum    Type = "enum"
	Symbols Type = "symbols" // comma separated USDT perpetuals
)

// ParamDef describes one parameter of a kind.
type ParamDef struct {
	Key      string
	Type     Type
	Default  any // int, float64, bool, string or []string
	Min, Max float64
	Choices  []string // Enum
	Help     string   // RU, one line
	Group    string   // "" (strategy), "risk", "costs"
}

// Values are the parameters of a bot, fully expanded (every key of the kind, defaults filled in).
type Values map[string]any

func (v Values) Float(k string) float64 {
	switch x := v[k].(type) {
	case float64:
		return x
	case int:
		return float64(x)
	case bool:
		if x {
			return 1
		}
	}
	return 0
}

func (v Values) Int(k string) int { return int(math.Round(v.Float(k))) }

func (v Values) Bool(k string) bool { b, _ := v[k].(bool); return b }

func (v Values) Str(k string) string { s, _ := v[k].(string); return s }

func (v Values) List(k string) []string {
	switch x := v[k].(type) {
	case []string:
		return x
	case []any:
		out := make([]string, 0, len(x))
		for _, e := range x {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

var symRe = regexp.MustCompile(`^[A-Z0-9]{2,20}USDT$`)

// Parse converts user text to the parameter's type and checks its limits.
func (d ParamDef) Parse(s string) (any, error) {
	s = strings.TrimSpace(s)
	switch d.Type {
	case Int, Float:
		f, err := strconv.ParseFloat(strings.ReplaceAll(s, "_", ""), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("%s: нужно число, а не %q", d.Key, s)
		}
		if d.Type == Int && f != math.Trunc(f) {
			return nil, fmt.Errorf("%s: нужно целое число", d.Key)
		}
		if (d.Min != 0 || d.Max != 0) && (f < d.Min || f > d.Max) {
			return nil, fmt.Errorf("%s: %s вне диапазона %s…%s", d.Key, s, fmtNum(d.Min), fmtNum(d.Max))
		}
		if d.Type == Int {
			return int(f), nil
		}
		return f, nil
	case Bool:
		switch strings.ToLower(s) {
		case "1", "true", "yes", "on", "да":
			return true, nil
		case "0", "false", "no", "off", "нет":
			return false, nil
		}
		return nil, fmt.Errorf("%s: нужно true или false", d.Key)
	case Enum:
		for _, c := range d.Choices {
			if strings.EqualFold(c, s) {
				return c, nil
			}
		}
		return nil, fmt.Errorf("%s: одно из %s", d.Key, strings.Join(d.Choices, " | "))
	case Symbols:
		var out []string
		for _, p := range strings.Split(s, ",") {
			p = strings.ToUpper(strings.TrimSpace(p))
			if p == "" {
				continue
			}
			if !strings.HasSuffix(p, "USDT") {
				p += "USDT"
			}
			if !symRe.MatchString(p) {
				return nil, fmt.Errorf("%s: %q не похож на символ USDT-фьючерса", d.Key, p)
			}
			out = append(out, p)
		}
		if len(out) == 0 || len(out) > 40 {
			return nil, fmt.Errorf("%s: от 1 до 40 символов через запятую", d.Key)
		}
		return out, nil
	}
	return nil, fmt.Errorf("%s: unknown type %s", d.Key, d.Type)
}

// normalize turns a JSON-decoded value into the parameter's Go type (and validates it).
func (d ParamDef) normalize(v any) (any, error) {
	switch x := v.(type) {
	case []any:
		parts := make([]string, 0, len(x))
		for _, e := range x {
			parts = append(parts, fmt.Sprint(e))
		}
		return d.Parse(strings.Join(parts, ","))
	case []string:
		return d.Parse(strings.Join(x, ","))
	case float64:
		return d.Parse(strconv.FormatFloat(x, 'g', -1, 64))
	case int:
		return d.Parse(strconv.Itoa(x))
	case bool:
		return d.Parse(strconv.FormatBool(x))
	case string:
		return d.Parse(x)
	}
	return nil, fmt.Errorf("%s: unsupported value %v", d.Key, v)
}

// Format renders a value for Telegram and for key=value input.
func Format(v any) string {
	switch x := v.(type) {
	case float64:
		return fmtNum(x)
	case []string:
		return strings.Join(x, ",")
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = fmt.Sprint(e)
		}
		return strings.Join(parts, ",")
	}
	return fmt.Sprint(v)
}

func fmtNum(f float64) string { return strconv.FormatFloat(f, 'g', 10, 64) }

// Mode of a bot.
type Mode string

const (
	Paper Mode = "paper"
	Live  Mode = "live"
)

// Spec is one immutable revision of a bot.
type Spec struct {
	Rev        int        `json:"rev"`
	Name       string     `json:"name"`
	Kind       string     `json:"kind"`
	Mode       Mode       `json:"mode"`
	Capital    float64    `json:"capital"`
	Notify     string     `json:"notify"` // none | closes | all
	Params     Values     `json:"params"`
	Hash       string     `json:"hash"`
	Code       string     `json:"code"` // kind version at creation
	Created    time.Time  `json:"created"`
	CreatedBy  int64      `json:"created_by"`
	Note       string     `json:"note,omitempty"`
	Retired    *time.Time `json:"retired,omitempty"`
	RetiredWhy string     `json:"retired_why,omitempty"`
	ReplacedBy int        `json:"replaced_by,omitempty"`
}

// Active reports whether the revision is running.
func (s Spec) Active() bool { return s.Retired == nil }

// Dir is the state folder of the revision.
func (s Spec) Dir(root string) string {
	return filepath.Join(root, fmt.Sprintf("%s.r%d", s.Name, s.Rev))
}

func specHash(kind string, mode Mode, capital float64, p Values) string {
	raw, _ := json.Marshal(struct {
		K string
		M Mode
		C float64
		P Values
	}{kind, mode, capital, p})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:6])
}

var nameRe = regexp.MustCompile(`^[a-z][a-z0-9._-]{1,31}$`)

// Registry is /data/engine/bots.json: every revision ever created. Only retire fields ever change.
type Registry struct {
	mu   sync.Mutex
	path string
	data struct {
		Seq  int    `json:"seq"`
		Bots []Spec `json:"bots"`
	}
}

// OpenRegistry loads (or starts) the registry file.
func OpenRegistry(path string) (*Registry, error) {
	r := &Registry{path: path}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &r.data); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return r, nil
}

func (r *Registry) save() error {
	raw, err := json.MarshalIndent(r.data, "", " ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(r.path), 0o755); err != nil {
		return err
	}
	tmp := r.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, r.path)
}

// Active are the running revisions, by name.
func (r *Registry) Active() []Spec {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Spec
	for _, s := range r.data.Bots {
		if s.Active() {
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Get is the active revision of name.
func (r *Registry) Get(name string) (Spec, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.data.Bots {
		if s.Name == name && s.Active() {
			return s, true
		}
	}
	return Spec{}, false
}

// History is every revision of name, oldest first.
func (r *Registry) History(name string) []Spec {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Spec
	for _, s := range r.data.Bots {
		if s.Name == name {
			out = append(out, s)
		}
	}
	return out
}

// Create inserts a new active revision; when old > 0 that revision is retired in the same write (replace).
func (r *Registry) Create(s Spec, old int, why string) (Spec, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, b := range r.data.Bots {
		if b.Name == s.Name && b.Active() && b.Rev != old {
			return Spec{}, fmt.Errorf("бот %s уже есть", s.Name)
		}
	}
	r.data.Seq++
	s.Rev = r.data.Seq
	now := time.Now().UTC()
	for i := range r.data.Bots {
		if old > 0 && r.data.Bots[i].Rev == old && r.data.Bots[i].Active() {
			r.data.Bots[i].Retired, r.data.Bots[i].RetiredWhy, r.data.Bots[i].ReplacedBy = &now, why, s.Rev
		}
	}
	r.data.Bots = append(r.data.Bots, s)
	if err := r.save(); err != nil {
		r.data.Bots = r.data.Bots[:len(r.data.Bots)-1]
		r.data.Seq--
		return Spec{}, err
	}
	return s, nil
}

// Retire ends the active revision of name.
func (r *Registry) Retire(name, why string) (Spec, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.data.Bots {
		if r.data.Bots[i].Name == name && r.data.Bots[i].Active() {
			now := time.Now().UTC()
			r.data.Bots[i].Retired, r.data.Bots[i].RetiredWhy = &now, why
			if err := r.save(); err != nil {
				r.data.Bots[i].Retired, r.data.Bots[i].RetiredWhy = nil, ""
				return Spec{}, err
			}
			return r.data.Bots[i], nil
		}
	}
	return Spec{}, fmt.Errorf("нет активного бота %s", name)
}

// Expand builds the full parameter set: the kind's defaults, then base (the previous revision when editing),
// then the user's key=value pairs. Unknown keys and bad values are errors.
func Expand(defs []ParamDef, base Values, set map[string]string) (Values, error) {
	out := Values{}
	byKey := map[string]ParamDef{}
	for _, d := range defs {
		byKey[d.Key] = d
		v, err := d.normalize(d.Default)
		if err != nil {
			return nil, fmt.Errorf("default %v", err)
		}
		out[d.Key] = v
	}
	for k, v := range base {
		d, ok := byKey[k]
		if !ok {
			continue // a parameter the kind no longer has
		}
		nv, err := d.normalize(v)
		if err != nil {
			return nil, err
		}
		out[k] = nv
	}
	var unknown []string
	for k, s := range set {
		d, ok := byKey[k]
		if !ok {
			unknown = append(unknown, k)
			continue
		}
		v, err := d.Parse(s)
		if err != nil {
			return nil, err
		}
		out[k] = v
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return nil, fmt.Errorf("нет параметра %s (список: /kind <вид>)", strings.Join(unknown, ", "))
	}
	return out, nil
}

// ParseArgs splits "a=1 b=x,y" into a map; words without '=' are returned in order.
func ParseArgs(s string) (words []string, set map[string]string, err error) {
	set = map[string]string{}
	for _, f := range strings.Fields(s) {
		k, v, ok := strings.Cut(f, "=")
		if !ok {
			words = append(words, f)
			continue
		}
		k = strings.ToLower(strings.TrimSpace(k))
		if k == "" {
			return nil, nil, fmt.Errorf("пустое имя параметра в %q", f)
		}
		if _, dup := set[k]; dup {
			return nil, nil, fmt.Errorf("параметр %s указан дважды", k)
		}
		set[k] = v
	}
	return words, set, nil
}
