package stripe

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func testTaxTable(t *testing.T, regions ...TaxRegion) *TaxTable {
	t.Helper()
	for i := range regions {
		if regions[i].Name == "" {
			regions[i].Name = "Tax"
		}
		if regions[i].Filing == 0 {
			regions[i].Filing = FileQuarterly
		}
	}
	table, err := NewTaxTable(regions...)
	if err != nil {
		t.Fatal(err)
	}
	return table
}

func TestTaxTableCalculate(t *testing.T) {
	table := testTaxTable(t,
		TaxRegion{Country: "us", State: "US-CA", Percentage: 7.25},
		TaxRegion{Country: "DE", Percentage: 19, Inclusive: true},
		TaxRegion{Country: "CA", Name: "GST", Percentage: 5},
		TaxRegion{Country: "CA", State: "QC", Name: "QST", Percentage: 9.975},
		TaxRegion{Country: "CA", State: "ON", Name: "HST", Percentage: 13, ReplacesCountry: true},
	)
	for _, tc := range []struct {
		name                 string
		addr                 Address
		amount               int64
		subtotal, tax, total int64
		codes                string
	}{
		{"state", Address{Country: "US", State: "CA"}, 4000, 4000, 290, 4290, "US-CA"},
		{"half a cent rounds up", Address{Country: "US", State: "ca"}, 200, 200, 15, 215, "US-CA"},
		{"unregistered state", Address{Country: "US", State: "TX"}, 4000, 4000, 0, 4000, ""},
		{"unregistered country", Address{Country: "JP"}, 4000, 4000, 0, 4000, ""},
		{"inclusive", Address{Country: "DE", State: "Berlin"}, 11900, 10000, 1900, 11900, "DE"},
		{"inclusive always adds up", Address{Country: "DE"}, 1000, 840, 160, 1000, "DE"},
		{"state adds to country", Address{Country: "CA", State: "QC"}, 10000, 10000, 1498, 11498, "CA CA-QC"},
		{"state replaces country", Address{Country: "CA", State: "ON"}, 10000, 10000, 1300, 11300, "CA-ON"},
		{"country only", Address{Country: "CA", State: "AB"}, 10000, 10000, 500, 10500, "CA"},
		{"no overflow", Address{Country: "CA", State: "AB"}, 1e17, 1e17, 5e15, 1.05e17, "CA"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := table.Calculate(tc.addr, tc.amount)
			if err != nil {
				t.Fatal(err)
			}
			if got.Subtotal != tc.subtotal || got.Tax != tc.tax || got.Total != tc.total {
				t.Errorf("got %d + %d = %d, want %d + %d = %d", got.Subtotal, got.Tax, got.Total, tc.subtotal, tc.tax, tc.total)
			}
			var codes []string
			for _, l := range got.Lines {
				codes = append(codes, l.Region.Code())
			}
			if s := strings.Join(codes, " "); s != tc.codes {
				t.Errorf("regions %q, want %q", s, tc.codes)
			}
		})
	}
}

// An address that cannot be placed must never silently mean "no tax".
func TestTaxTableVagueAddress(t *testing.T) {
	table := testTaxTable(t, TaxRegion{Country: "US", State: "CA", Percentage: 7.25})
	for _, addr := range []Address{{}, {Country: "Germany"}, {Country: "US"}, {Country: "US", State: "California"}} {
		if _, err := table.Calculate(addr, 100); !errors.Is(err, ErrTaxLocation) {
			t.Errorf("%+v: got %v, want ErrTaxLocation", addr, err)
		}
	}
}

func TestNewTaxTableRejects(t *testing.T) {
	ok := TaxRegion{Country: "DE", Name: "VAT", Percentage: 19, Filing: FileMonthly}
	with := func(f func(*TaxRegion)) TaxRegion { r := ok; f(&r); return r }
	for name, regions := range map[string][]TaxRegion{
		"country name":    {with(func(r *TaxRegion) { r.Country = "Germany" })},
		"UK":              {with(func(r *TaxRegion) { r.Country = "UK" })},
		"state name":      {with(func(r *TaxRegion) { r.State = "Bavaria" })},
		"no name":         {with(func(r *TaxRegion) { r.Name = "" })},
		"negative":        {with(func(r *TaxRegion) { r.Percentage = -1 })},
		"too precise":     {with(func(r *TaxRegion) { r.Percentage = 1.23456 })},
		"no filing":       {with(func(r *TaxRegion) { r.Filing = 0 })},
		"filing of 5":     {with(func(r *TaxRegion) { r.Filing = 5 })},
		"due day":         {with(func(r *TaxRegion) { r.DueDay = 32 })},
		"replaces itself": {with(func(r *TaxRegion) { r.ReplacesCountry = true })},
		"duplicate":       {ok, with(func(r *TaxRegion) { r.Country = "de" })},
		"mixed inclusive": {ok, with(func(r *TaxRegion) { r.State = "BY"; r.Inclusive = true })},
	} {
		if _, err := NewTaxTable(regions...); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	if _, err := NewTaxTable(ok); err != nil {
		t.Error(err)
	}
}

func TestTaxPeriodsAndDueDates(t *testing.T) {
	date := func(s string) time.Time {
		d, err := time.Parse(time.DateOnly, s)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	for _, tc := range []struct {
		region          TaxRegion
		at              string
		start, end, due string
	}{
		{TaxRegion{Filing: FileMonthly, DueDay: 20}, "2026-02-28", "2026-02-01", "2026-03-01", "2026-03-20"},
		{TaxRegion{Filing: FileMonthly, DueDay: 31}, "2026-01-01", "2026-01-01", "2026-02-01", "2026-02-28"},
		{TaxRegion{Filing: FileQuarterly, DueDay: 31}, "2026-09-30", "2026-07-01", "2026-10-01", "2026-10-31"},
		// UK VAT: one month and seven days after the period.
		{TaxRegion{Filing: FileQuarterly, DueDay: 7, DueMonth: 2}, "2026-12-27", "2026-10-01", "2027-01-01", "2027-02-07"},
		// Quarters starting in March, crossing the year.
		{TaxRegion{Filing: FileQuarterly, YearStart: time.March, DueDay: 20}, "2027-01-15", "2026-12-01", "2027-03-01", "2027-03-20"},
		{TaxRegion{Filing: FileYearly, YearStart: time.April, DueDay: 31}, "2027-03-31", "2026-04-01", "2027-04-01", "2027-04-30"},
	} {
		start, end := tc.region.periodAt(date(tc.at))
		due := tc.region.dueDate(end)
		if !start.Equal(date(tc.start)) || !end.Equal(date(tc.end)) || !due.Equal(date(tc.due)) {
			t.Errorf("%+v at %s: got %s..%s due %s", tc.region, tc.at,
				start.Format(time.DateOnly), end.Format(time.DateOnly), due.Format(time.DateOnly))
		}
	}
}
