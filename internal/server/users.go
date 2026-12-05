package server

import (
	"sync"

	"github.com/google/uuid"
)

const (
	roleUser  = "USER"
	roleAdmin = "ADMIN"

	providerGoogle = "google"
)

type user struct {
	ID      string
	Email   string
	Name    string
	Role    string
	Active  bool
	subject string
}

// userStore keeps users in memory; it is deliberately disposable for the POC.
// Identities are keyed by provider + subject, never by email.
type userStore struct {
	mu         sync.Mutex
	byID       map[string]*user
	byIdentity map[string]string
}

func newUserStore() *userStore {
	return &userStore{byID: map[string]*user{}, byIdentity: map[string]string{}}
}

// signIn provisions the user on first login and refreshes profile and role on
// every login. It returns a copy.
func (s *userStore) signIn(provider, subject, email, name, role string) user {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := provider + "\x00" + subject
	id, ok := s.byIdentity[key]
	if !ok {
		id = uuid.NewString()
		s.byIdentity[key] = id
		s.byID[id] = &user{ID: id, Active: true, subject: subject}
	}
	u := s.byID[id]
	u.Email, u.Name, u.Role = email, name, role
	return *u
}

func (s *userStore) get(id string) (user, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.byID[id]
	if !ok {
		return user{}, false
	}
	return *u, true
}

func (s *userStore) setActive(id string, active bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.byID[id]
	if ok {
		u.Active = active
	}
	return ok
}
