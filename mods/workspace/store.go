// Package workspace stores versioned analysis documents outside the public
// file tree. The caller supplies the authenticated principal, never a path.
package workspace

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/uuid/v5"
)

var (
	ErrMissing  = errors.New("document not found")
	ErrDenied   = errors.New("this account cannot perform that action")
	ErrConflict = errors.New("the document changed; reload it before saving")
	ErrInvalid  = errors.New("invalid workspace document")
	account     = regexp.MustCompile(`^[A-Z_][A-Z0-9_$]{0,79}$`)
	// All HTTP listeners in one Neo process share the preference directory.
	mu sync.RWMutex
)

const retained = 24
const maxContent = 512 << 10

type Store struct{ dir string }

type Command struct {
	Action   string            `json:"action"`
	Expected int               `json:"expected"`
	Name     string            `json:"name"`
	Kind     string            `json:"kind"`
	Content  string            `json:"content"`
	Grants   map[string]string `json:"grants"`
	Revision int               `json:"revision"`
}

type Change struct {
	Revision int       `json:"revision"`
	Author   string    `json:"author"`
	At       time.Time `json:"at"`
	Action   string    `json:"action"`
}

type revision struct {
	Change
	Content string `json:"content"`
}
type Summary struct {
	ID        string    `json:"id"`
	Owner     string    `json:"owner"`
	Name      string    `json:"name"`
	Kind      string    `json:"kind"`
	Version   int       `json:"version"`
	Published int       `json:"published"`
	Updated   time.Time `json:"updated"`
	Role      string    `json:"role,omitempty"`
}
type document struct {
	Summary
	Grants    map[string]string `json:"grants"`
	Revisions []revision        `json:"revisions"`
}
type View struct {
	Summary
	Grants   map[string]string `json:"grants,omitempty"`
	Changes  []Change          `json:"changes"`
	Content  string            `json:"content"`
	Revision int               `json:"revision"`
}

func Open(dir string, mounts []string) (*Store, error) {
	unavailable := errors.New("set --pref to a private directory outside file mounts to enable My workspace")
	// Resolve the parent before creating anything in a served directory.
	parent, err := filepath.EvalSymlinks(filepath.Dir(dir))
	if err != nil {
		return nil, unavailable
	}
	root := filepath.Join(parent, filepath.Base(dir))
	for _, mount := range mounts {
		real, err := filepath.EvalSymlinks(mount)
		if err != nil {
			return nil, unavailable
		}
		for _, pair := range [][2]string{{real, root}, {root, real}} {
			rel, err := filepath.Rel(pair[0], pair[1])
			if err == nil && (rel == "." || filepath.IsLocal(rel)) {
				return nil, unavailable
			}
		}
	}
	if err := os.Mkdir(root, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, unavailable
	}
	if info, err := os.Lstat(root); err != nil || !info.IsDir() {
		return nil, unavailable
	}
	return &Store{root}, nil
}

func (s *Store) path(id string) string { return filepath.Join(s.dir, id+".json") }
func (s *Store) load(id string) (*document, error) {
	key, err := uuid.FromString(id)
	if err != nil || id != key.String() {
		return nil, ErrMissing
	}
	data, err := os.ReadFile(s.path(id))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrMissing
	}
	if err != nil {
		return nil, err
	}
	d := &document{}
	if json.Unmarshal(data, d) != nil || d.ID != id || len(d.Revisions) == 0 || d.Version != d.Revisions[0].Revision {
		return nil, errors.New("workspace storage could not be read")
	}
	return d, nil
}

func (d *document) summary(user string) (Summary, error) {
	info := d.Summary
	if user == d.Owner {
		info.Role = "owner"
	} else {
		info.Role = d.Grants[user]
		switch info.Role {
		case "editor":
		case "viewer":
			if d.Published == 0 {
				return Summary{}, ErrMissing
			}
			info.Version = d.Published
			for _, r := range d.Revisions {
				if r.Revision == d.Published {
					info.Updated = r.At
					break
				}
			}
		default:
			return Summary{}, ErrMissing
		}
	}
	return info, nil
}

func (d *document) view(user string, n int) (View, error) {
	summary, err := d.summary(user)
	if err != nil {
		return View{}, err
	}
	v := View{Summary: summary}
	if summary.Role == "owner" {
		v.Grants = d.Grants
	}
	if n == 0 {
		n = summary.Version
	}
	for _, r := range d.Revisions {
		if summary.Role == "viewer" && r.Revision != d.Published {
			continue
		}
		v.Changes = append(v.Changes, r.Change)
		if n == r.Revision {
			v.Content = r.Content
			v.Revision = n
		}
	}
	if v.Revision == 0 {
		return View{}, ErrMissing
	}
	return v, nil
}

func (s *Store) List(user string) ([]Summary, error) {
	mu.RLock()
	defer mu.RUnlock()
	files, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	list := []Summary{}
	for _, file := range files {
		if !file.Type().IsRegular() || !strings.HasSuffix(file.Name(), ".json") {
			continue
		}
		d, err := s.load(strings.TrimSuffix(file.Name(), ".json"))
		if err != nil {
			return nil, err
		}
		if item, err := d.summary(user); err == nil {
			list = append(list, item)
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Updated.After(list[j].Updated) })
	return list, nil
}
func (s *Store) Read(user, id string, n int) (View, error) {
	mu.RLock()
	defer mu.RUnlock()
	d, err := s.load(id)
	if err != nil {
		return View{}, err
	}
	return d.view(user, n)
}
func (s *Store) Remove(user, id string, expected int) error {
	mu.Lock()
	defer mu.Unlock()
	d, err := s.load(id)
	if err != nil {
		return err
	}
	if user != d.Owner {
		return ErrDenied
	}
	if expected != d.Version {
		return ErrConflict
	}
	return os.Remove(s.path(id))
}

func (s *Store) Save(user, id string, cmd Command, now time.Time) (View, error) {
	mu.Lock()
	defer mu.Unlock()
	var d *document
	if user == "" {
		return View{}, ErrDenied
	}
	if id == "" {
		cmd.Name = strings.TrimSpace(cmd.Name)
		if cmd.Action != "save" || cmd.Name == "" || len(cmd.Name) > 255 {
			return View{}, ErrInvalid
		}
		switch cmd.Kind {
		case "sql", "tql", "wrk", "dsh", "taz", "md", "txt", "json", "csv", "analysis":
		default:
			return View{}, ErrInvalid
		}
		key, err := uuid.NewV4()
		if err != nil {
			return View{}, err
		}
		d = &document{Summary: Summary{ID: key.String(), Owner: user, Name: cmd.Name, Kind: cmd.Kind}}
	} else {
		var err error
		d, err = s.load(id)
		if err != nil {
			return View{}, err
		}
		if user != d.Owner && (d.Grants[user] != "editor" || cmd.Action != "save") {
			return View{}, ErrDenied
		}
	}
	if cmd.Expected != d.Version {
		return View{}, ErrConflict
	}
	switch cmd.Action {
	case "save":
		if len(cmd.Content) > maxContent {
			return View{}, fmt.Errorf("%w: 512 KiB maximum", ErrInvalid)
		}
		if d.Kind == "analysis" {
			clean, err := normalizeAnalysis(cmd.Content)
			if err != nil {
				return View{}, err
			}
			cmd.Content = clean
		}
	case "share":
		if len(cmd.Grants) > 100 {
			return View{}, ErrInvalid
		}
		d.Grants = map[string]string{}
		for name, role := range cmd.Grants {
			name = strings.ToUpper(strings.TrimSpace(name))
			if !account.MatchString(name) || name == d.Owner || (role != "editor" && role != "viewer") {
				return View{}, ErrInvalid
			}
			d.Grants[name] = role
		}
		cmd.Content = d.Revisions[0].Content
	case "publish", "restore":
		if cmd.Revision <= 0 {
			return View{}, ErrInvalid
		}
		v, err := d.view(user, cmd.Revision)
		if err != nil {
			return View{}, err
		}
		cmd.Content = v.Content
		if cmd.Action == "publish" {
			d.Published = d.Version + 1
		}
	default:
		return View{}, ErrInvalid
	}
	d.Version++
	d.Updated = now
	r := revision{Change: Change{Revision: d.Version, Author: user, At: now, Action: cmd.Action}, Content: cmd.Content}
	d.Revisions = append([]revision{r}, d.Revisions...)
	if len(d.Revisions) > retained {
		drop := len(d.Revisions) - 1
		if d.Revisions[drop].Revision == d.Published {
			drop--
		}
		d.Revisions = append(d.Revisions[:drop], d.Revisions[drop+1:]...)
	}
	out, err := os.CreateTemp(s.dir, ".pending-*")
	if err != nil {
		return View{}, err
	}
	defer os.Remove(out.Name())
	err = json.NewEncoder(out).Encode(d)
	if err == nil {
		err = out.Sync()
	}
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return View{}, err
	}
	if err = os.Rename(out.Name(), s.path(d.ID)); err != nil {
		return View{}, err
	}
	return d.view(user, 0)
}
