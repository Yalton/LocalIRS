package app

import "testing"

func TestNewHandlerAndServicesIncludesTheSynchronizer(t *testing.T) {
	_, services, err := NewHandlerAndServices(Config{
		AuthToken:     "operator-token",
		PaimonBaseURL: "http://paimon.test",
		PaimonToken:   "paimon-token",
	}, nil, nil)
	if err != nil {
		t.Fatalf("assemble services: %v", err)
	}
	if services.Sync == nil {
		t.Fatalf("production dependency graph must include the synchronizer")
	}
}
