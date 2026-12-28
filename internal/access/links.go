package access

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// joinLinkTTLs is how long a link may work, by the hours the page asks for.
var joinLinkTTLs = map[int]time.Duration{
	0:   7 * 24 * time.Hour,
	1:   time.Hour,
	24:  24 * time.Hour,
	168: 7 * 24 * time.Hour,
}

type joinLink struct {
	Group   string    `json:"group"`
	By      string    `json:"by"`
	Expires time.Time `json:"expires"`
	UsedBy  string    `json:"used_by,omitempty"` // kept until it expires, so that person can open it again
}

// joinLinks keeps only a hash of each token, so the file alone lets nobody in.
type joinLinks struct {
	mu   sync.Mutex
	path string // empty: kept in memory only
	byID map[string]joinLink
}

func loadJoinLinks(dir string) *joinLinks {
	l := &joinLinks{byID: map[string]joinLink{}}
	if dir == "" {
		return l
	}
	l.path = filepath.Join(dir, "join-links.json")
	if b, err := os.ReadFile(l.path); err == nil {
		if err := json.Unmarshal(b, &l.byID); err != nil {
			log.Printf("[access] %s is unreadable, starting a new one: %v", l.path, err)
			l.byID = map[string]joinLink{}
		}
	}
	return l
}

func linkID(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (l *joinLinks) create(group, by string, ttl time.Duration, now time.Time) (token string) {
	b := make([]byte, 24)
	rand.Read(b)
	token = base64.RawURLEncoding.EncodeToString(b)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.byID[linkID(token)] = joinLink{Group: group, By: by, Expires: now.Add(ttl).UTC()}
	l.save()
	return token
}

func (l *joinLinks) find(token string, now time.Time) (joinLink, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	j, ok := l.byID[linkID(token)]
	return j, ok && now.Before(j.Expires)
}

// Marks the link used on disk before anyone is added, so a failed write cannot let a second person in.
func (l *joinLinks) claim(token, email string) error {
	return l.mark(token, email)
}

func (l *joinLinks) unclaim(token string) error {
	return l.mark(token, "")
}

func (l *joinLinks) mark(token, email string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	id := linkID(token)
	j, ok := l.byID[id]
	if !ok {
		return nil
	}
	before := j
	j.UsedBy = email
	l.byID[id] = j
	if l.path == "" {
		return nil
	}
	if err := writeState(l.path, l.byID); err != nil {
		l.byID[id] = before
		return err
	}
	return nil
}

func (l *joinLinks) revoke(id string) (joinLink, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	j, ok := l.byID[id]
	if ok {
		delete(l.byID, id)
		l.save()
	}
	return j, ok
}

// pending lists links nobody has used yet, and forgets expired ones on the way.
func (l *joinLinks) pending(now time.Time) map[string]joinLink {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := map[string]joinLink{}
	changed := false
	for id, j := range l.byID {
		if !now.Before(j.Expires) {
			delete(l.byID, id)
			changed = true
		} else if j.UsedBy == "" {
			out[id] = j
		}
	}
	if changed {
		l.save()
	}
	return out
}

func (l *joinLinks) save() {
	if l.path == "" {
		return
	}
	if err := writeState(l.path, l.byID); err != nil {
		log.Printf("[access] could not save join links: %v", err)
	}
}
