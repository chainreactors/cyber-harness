package truncate

import "sync"

// Samples counts messages and keeps up to a fixed number of distinct,
// whitespace-collapsed and clipped examples. It is safe for concurrent use.
type Samples struct {
	mu       sync.Mutex
	maxItems int
	maxLen   int
	total    int
	seen     map[string]struct{}
	items    []string
}

func NewSamples(maxItems, maxLen int) *Samples {
	return &Samples{maxItems: maxItems, maxLen: maxLen}
}

// Add counts one occurrence and records msg as an example when it is
// non-empty, not yet seen and the example limit is not reached.
func (s *Samples) Add(msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.total++
	clipped := Clip(msg, s.maxLen)
	if clipped == "" || len(s.items) >= s.maxItems {
		return
	}
	if _, dup := s.seen[clipped]; dup {
		return
	}
	if s.seen == nil {
		s.seen = make(map[string]struct{}, s.maxItems)
	}
	s.seen[clipped] = struct{}{}
	s.items = append(s.items, clipped)
}

func (s *Samples) Total() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.total
}

func (s *Samples) Items() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.items...)
}
