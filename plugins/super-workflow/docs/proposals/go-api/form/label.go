package form

import "errors"

// UsageLabel is a usage label grammar: ^[a-z0-9][a-z0-9_-]*$.
type UsageLabel struct{}

// ErrNotUsageLabel is the refusal of a string that is not a UsageLabel.
var ErrNotUsageLabel = errors.New("want [a-z0-9][a-z0-9_-]*")

var _ Patterned = UsageLabel{}

func (UsageLabel) Name() string    { return "usage-label" }
func (UsageLabel) Pattern() string { return "^[a-z0-9][a-z0-9_-]*$" }
func (UsageLabel) Samples() []string {
	return []string{"judge", "roast-design", "phase_1", "a", "0"}
}

func (UsageLabel) Check(s string) error {
	if len(s) == 0 || !isLowerAlphaNum(s[0]) {
		return ErrNotUsageLabel
	}
	for i := 1; i < len(s); i++ {
		b := s[i]
		if !isLowerAlphaNum(b) && b != '_' && b != '-' {
			return ErrNotUsageLabel
		}
	}
	return nil
}

func isLowerAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
}

func init() {
	Register[UsageLabel]()
}
