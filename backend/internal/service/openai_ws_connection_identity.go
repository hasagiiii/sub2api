package service

import "time"

// openAIWSConnectionIdentity records the route that established a socket.
// Request admission checks current account eligibility; this separate check
// prevents a newly selected account snapshot from reusing an older route.
type openAIWSConnectionIdentity struct {
	fingerprint [32]byte
	createdAt   time.Time
}

func newOpenAIWSConnectionIdentity(account *Account) *openAIWSConnectionIdentity {
	return &openAIWSConnectionIdentity{
		fingerprint: openAITurnRouteFingerprint(account),
		createdAt:   time.Now(),
	}
}

func (identity *openAIWSConnectionIdentity) check(account *Account) error {
	if identity == nil || account == nil ||
		identity.fingerprint != openAITurnRouteFingerprint(account) ||
		time.Since(identity.createdAt) >= openAIWSConnMaxAge {
		return denyOpenAITurn("connection_binding_expired")
	}
	return nil
}
