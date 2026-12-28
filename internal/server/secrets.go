package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Icewater1337/fride/internal/bucket"
	"github.com/Icewater1337/fride/internal/handed"
	"github.com/Icewater1337/fride/internal/vault"
)

// The buckets' secrets beside their git logins (docs/BUCKETS.md, "Secrets").
// They go one way: in here, encrypted onto this computer's disk, and to the
// bucket at its start. Nothing answers with a value.

// secretInfos are a bucket's secrets without their values, which needs no key.
// With an error they are those that can be read.
func (s *Server) secretInfos(id string) ([]bucket.SecretInfo, error) {
	notes, err := s.buckets.keep.Vault().Notes(id)
	if err != nil {
		return nil, fmt.Errorf("the secrets of this bucket cannot be read: %w", err)
	}
	out := []bucket.SecretInfo{}
	var errs []error
	for name, raw := range notes {
		if !strings.HasPrefix(name, vault.Secret("")) {
			continue
		}
		var i bucket.SecretInfo
		if err := json.Unmarshal(raw, &i); err != nil || vault.Secret(i.Key()) != name {
			errs = append(errs, fmt.Errorf("%s is damaged; set it again, or remove it", name))
			continue
		}
		out = append(out, i)
	}
	slices.SortFunc(out, func(a, b bucket.SecretInfo) int { return strings.Compare(a.Key(), b.Key()) })
	return out, errors.Join(errs...)
}

// secretsOf are a bucket's secrets for its engine. One whose value cannot be
// read is an error, and among them without it.
func (s *Server) secretsOf(b bucket.Bucket) ([]bucket.Secret, error) {
	infos, err := s.secretInfos(b.ID)
	errs := []error{err}
	var out []bucket.Secret
	for _, i := range infos {
		v, err := s.buckets.keep.Vault().Get(b.ID, vault.Secret(i.Key()))
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", i.Label(), err))
		}
		out = append(out, bucket.Secret{SecretInfo: i, Value: string(v)})
	}
	return out, errors.Join(errs...)
}

// secretView is what is shown of a secret.
type secretView struct {
	bucket.SecretInfo
	Label string `json:"label"`
	// Guarded says that the bucket has a placeholder and never the value.
	Guarded bool `json:"guarded"`
	// Gone says that the task it is for is not there any more.
	Gone bool `json:"gone,omitempty"`
}

// taskCreated is when a bucket's task was made, zero where it has none of that
// name.
func (s *Server) taskCreated(id, slug string) (t time.Time) {
	for _, e := range s.boardOf(id) {
		if e["slug"] == slug {
			at, _ := e["created"].(string)
			t, _ = time.Parse(time.RFC3339Nano, at)
		}
	}
	return t
}

// handleSecrets: GET /api/buckets/<id>/secrets lists them, PUT sets one, and
// DELETE …?kind=&name=&repo=&task= removes one.
func (s *Server) handleSecrets(w http.ResponseWriter, r *http.Request, id string) {
	b, err := s.buckets.m.Get(id)
	if err != nil || id == bucket.Default {
		writeErr(w, 404, fmt.Errorf("no bucket %q with secrets of its own", id))
		return
	}
	list := func(code int) {
		infos, err := s.secretInfos(id)
		if infos == nil {
			writeErr(w, 500, err)
			return
		}
		problems := []string{}
		if err != nil {
			problems = strings.Split(err.Error(), "\n")
		}
		out := []secretView{}
		for _, i := range infos {
			out = append(out, secretView{SecretInfo: i, Label: i.Label(), Guarded: len(i.Guarded(b)) > 0,
				Gone: i.Task != "" && !s.taskCreated(id, i.Task).Equal(i.TaskCreated)})
		}
		if v, _ := s.findBucket(id); v.Info != nil {
			problems = append(problems, v.Info.Problems...)
		}
		writeJSON(w, code, map[string]any{"secrets": out, "problems": problems})
	}
	keep := s.buckets.keep.Vault()
	switch r.Method {
	case http.MethodGet:
		list(200)
		return

	case http.MethodPut:
		var sec bucket.Secret
		// The decoder's own error could quote what was typed.
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&sec); err != nil {
			writeErr(w, 400, errors.New("that is no secret: a JSON object with kind, name and value"))
			return
		}
		sec.Changed, sec.TaskCreated = time.Now().UTC().Truncate(time.Second), time.Time{}
		if sec.Task != "" {
			if sec.TaskCreated = s.taskCreated(id, sec.Task); sec.TaskCreated.IsZero() {
				writeErr(w, 400, fmt.Errorf("the bucket has no task %q", sec.Task))
				return
			}
		}
		err := sec.Validate(b)
		if err == nil && sec.Kind == bucket.SecretSSH {
			err = handed.CheckKey(sec.Value)
		}
		if err != nil {
			writeErr(w, 400, err)
			return
		}
		if err := keep.Put(id, vault.Secret(sec.Key()), []byte(sec.Value), sec.SecretInfo); err != nil {
			writeErr(w, 500, err)
			return
		}

	case http.MethodDelete:
		q := r.URL.Query()
		i := bucket.SecretInfo{Kind: q.Get("kind"), Name: q.Get("name"), Repo: q.Get("repo"), Task: q.Get("task")}
		notes, err := keep.Notes(id)
		if err != nil {
			writeErr(w, 500, err)
			return
		}
		if _, ok := notes[vault.Secret(i.Key())]; !ok {
			writeErr(w, 404, fmt.Errorf("the bucket has no such secret"))
			return
		}
		if err := keep.Remove(id, vault.Secret(i.Key())); err != nil {
			writeErr(w, 500, err)
			return
		}

	default:
		writeErr(w, 405, fmt.Errorf("method not allowed"))
		return
	}
	if err := s.buckets.m.Apply(id); err != nil {
		writeErr(w, 502, fmt.Errorf("saved, but the running bucket did not take it: %w", err))
		return
	}
	if e := s.buckets.m.Engine(id); e != nil { // what came of it there
		if err := s.syncEngine(r.Context(), e); err != nil {
			log.Printf("bucket %s: %v", id, err)
		}
	}
	list(200)
}
