package service

import (
	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
)

// lookupAnswers is what a launcher sends at most: a root whose dependencies
// are being prepared, and the final answer.
const lookupAnswers = 2

// openLookup lets a connection start before its launcher knows the project.
// The launcher picks a random name for it. Everyone who can reach the private
// socket can already select any registered project, so the name only has to be
// unique.
func (s *Service) openLookup(name string) (chan bridge.Lookup, error) {
	if len(name) < 16 || len(name) > 64 {
		return nil, failure(contract.CodeInvalidConfiguration, nil)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.lookups[name]; exists {
		return nil, failure(contract.CodeConflict, nil)
	}
	answers := make(chan bridge.Lookup, lookupAnswers)
	if s.lookups == nil {
		s.lookups = make(map[string]chan bridge.Lookup)
	}
	s.lookups[name] = answers
	return answers, nil
}

func (s *Service) closeLookup(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.lookups, name)
}

func (s *Service) answerLookup(request Request) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	answers, ok := s.lookups[request.Lookup]
	if !ok {
		return failure(contract.CodeUnknownContext, nil)
	}
	answer := bridge.Lookup{Root: request.Selection.Root, Profile: request.Selection.Profile, Preparing: request.Preparing, Failed: request.Failed}
	select {
	case answers <- answer:
		return nil
	default:
		return failure(contract.CodeOverloaded, nil)
	}
}
