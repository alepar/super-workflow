package form_test

import (
	"errors"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/form"
)

func TestUsageLabel(t *testing.T) {
	t.Parallel()
	accepts[form.UsageLabel](t,
		[]string{
			"judge",
			"roast-design",
			"phase_1",
			"a",
			"z",
			"0",
			"9",
			"0_start",
			"a-b_c-09",
			"coordinator",
			"a--b__c",
			"x-",
			"x_",
		},
		[]string{
			"",
			"-",
			"_",
			"-judge",
			"_judge",
			"Judge",
			"TOTAL",
			"roast_Design",
			"a b",
			" judge",
			"judge ",
			"a\tb",
			"a\nb",
			"a\x00b",
			"a.b",
			"a/b",
			"a:b",
			"a+b",
			"café",
			"\xff",
		},
	)

	// Empty string refuses with ErrEmpty wrapped in *form.Error.
	if _, err := form.Parse[form.UsageLabel](""); !errors.Is(err, form.ErrEmpty) {
		t.Fatalf("Parse(\"\") = %v, want ErrEmpty", err)
	} else {
		var fe *form.Error
		if !errors.As(err, &fe) || fe.Grammar != "usage-label" {
			t.Fatalf("Parse(\"\") error = %#v, want *form.Error{Grammar: \"usage-label\"}", err)
		}
	}

	// Invalid UTF-8 refuses with ErrInvalidUTF8 wrapped in *form.Error.
	if _, err := form.Parse[form.UsageLabel]("\xff"); !errors.Is(err, form.ErrInvalidUTF8) {
		t.Fatalf("Parse(\"\\xff\") = %v, want ErrInvalidUTF8", err)
	}

	// Non-matching UTF-8 refuses with ErrNotUsageLabel wrapped in *form.Error.
	if _, err := form.Parse[form.UsageLabel]("TOTAL"); !errors.Is(err, form.ErrNotUsageLabel) {
		t.Fatalf("Parse(\"TOTAL\") = %v, want ErrNotUsageLabel", err)
	}

	// Direct Check("") also refuses with ErrNotUsageLabel.
	if err := (form.UsageLabel{}).Check(""); !errors.Is(err, form.ErrNotUsageLabel) {
		t.Fatalf("UsageLabel.Check(\"\") = %v, want ErrNotUsageLabel", err)
	}

	s := form.Of[form.UsageLabel]{}.Schema()
	if s.Grammar != "usage-label" || s.Pattern != "^[a-z0-9][a-z0-9_-]*$" || s.Example != "judge" || s.Values != nil {
		t.Fatalf("UsageLabel schema = %+v", s)
	}
}
