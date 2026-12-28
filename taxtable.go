package stripe

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
	"time"
)

// ErrTaxLocation is returned when an address is too incomplete to decide which
// tax applies, e.g. it has no country, or no state in a country where the
// table has per-state rates. Ask the customer for the missing part instead of
// charging no tax by accident.
var ErrTaxLocation = errors.New("stripe: address is not precise enough to determine tax")

// TaxFrequency is how often a tax return is filed, as a number of months.
type TaxFrequency int

const (
	FileMonthly      TaxFrequency = 1
	FileBimonthly    TaxFrequency = 2 // every two months.
	FileQuarterly    TaxFrequency = 3
	FileSemiannually TaxFrequency = 6
	FileYearly       TaxFrequency = 12
)

// TaxRegion is one row of a TaxTable: a place where you are registered to
// collect tax, the rate you charge there and how you file it.
//
// Rates, deadlines and frequencies are yours to supply. This package ships
// none, because they change and depend on your registration and product.
type TaxRegion struct {
	Country string // two-letter ISO country code, e.g. "US", "DE", "GB".
	// State is the state/province code, e.g. "CA". Empty means the whole country.
	State string
	Name  string // shown to customers, e.g. "VAT" or "Sales Tax".
	// Percentage is the rate, e.g. 7.25 for 7.25%, with up to 4 decimals.
	Percentage float64
	Inclusive  bool   // true if your prices already contain the tax.
	TaxType    string // e.g. "vat", "sales_tax", "gst" (see TaxRateParams).

	// ReplacesCountry makes a state rate apply instead of the country-wide one
	// (e.g. Ontario's HST). By default both apply (e.g. GST plus BC's PST).
	ReplacesCountry bool

	// Filing is how often you file a return for this region. Required.
	Filing TaxFrequency
	// YearStart is the first month of the filing year, for regions whose
	// periods do not follow calendar quarters. Defaults to January.
	YearStart time.Month
	// DueDay is the day of the month a return is due, e.g. 20. A day past the
	// end of a month means its last day, so 31 is "end of month". Zero leaves
	// TaxFiling.DueDate unset.
	DueDay int
	// DueMonth is the month a return is due, counted from the end of the
	// period: 1 (the default) is the month right after it.
	DueMonth int
	// Since is the date your registration started. When set, every period from
	// then on is notified, including any that were missed. When zero, only the
	// most recently closed period is.
	Since time.Time

	// HowToFile is free text included in TaxFiling.Guide: the portal's URL,
	// your registration number, which form to use, and so on.
	HowToFile string
}

// Code identifies the region: "DE", or "US-CA" when it has a State.
func (r TaxRegion) Code() string {
	if r.State == "" {
		return r.Country
	}
	return r.Country + "-" + r.State
}

func (r TaxRegion) validate() error {
	units := r.Percentage * taxUnitsPerPercent
	switch {
	case len(r.Country) != 2:
		return fmt.Errorf("Country %q must be a two-letter ISO code", r.Country)
	case r.Country == "UK":
		return errors.New(`Country "UK" is not an ISO code, use "GB"`)
	case r.State != "" && !isStateCode(r.State):
		return fmt.Errorf("State %q must be a short code such as \"CA\"", r.State)
	case r.Name == "":
		return errors.New("Name is required")
	case !(r.Percentage >= 0 && r.Percentage <= 100):
		return fmt.Errorf("Percentage %v must be between 0 and 100", r.Percentage)
	case math.Abs(units-math.Round(units)) > 1e-6:
		return fmt.Errorf("Percentage %v has more than 4 decimals", r.Percentage)
	case r.ReplacesCountry && r.State == "":
		return errors.New("ReplacesCountry requires a State")
	case r.Filing < 1 || r.Filing > 12 || 12%r.Filing != 0:
		return errors.New("Filing is required (FileMonthly, FileQuarterly, ...)")
	case r.YearStart < 0 || r.YearStart > 12:
		return fmt.Errorf("YearStart %d is not a month", int(r.YearStart))
	case r.DueDay < 0 || r.DueDay > 31:
		return fmt.Errorf("DueDay %d must be between 1 and 31", r.DueDay)
	case r.DueMonth < 0:
		return fmt.Errorf("DueMonth %d must not be negative", r.DueMonth)
	}
	return nil
}

// periodAt returns the filing period containing t, in t's location. end is
// exclusive.
func (r TaxRegion) periodAt(t time.Time) (start, end time.Time) {
	first := r.YearStart
	if first == 0 {
		first = time.January
	}
	months := int(r.Filing)
	into := (int(t.Month()) - int(first) + 12) % 12 % months
	start = time.Date(t.Year(), t.Month()-time.Month(into), 1, 0, 0, 0, 0, t.Location())
	return start, start.AddDate(0, months, 0)
}

// dueDate returns the filing deadline for a period ending at end (exclusive).
func (r TaxRegion) dueDate(end time.Time) time.Time {
	if r.DueDay == 0 {
		return time.Time{}
	}
	month := end
	if r.DueMonth > 1 {
		month = end.AddDate(0, r.DueMonth-1, 0)
	}
	lastDay := month.AddDate(0, 1, -1).Day()
	return month.AddDate(0, 0, min(r.DueDay, lastDay)-1)
}

// TaxTable is a validated list of the regions you collect tax in. It is
// immutable and safe for concurrent use.
type TaxTable struct {
	regions   []TaxRegion
	byCode    map[string]TaxRegion
	hasStates map[string]bool // countries with per-state rows.
}

// NewTaxTable validates regions and builds a table from them. Country and
// State codes are case-insensitive. Each Country + State pair may appear once.
//
//	table, err := stripe.NewTaxTable(
//	    stripe.TaxRegion{Country: "US", State: "CA", Name: "Sales Tax", Percentage: 7.25, Filing: stripe.FileQuarterly, DueDay: 31},
//	    stripe.TaxRegion{Country: "DE", Name: "VAT", Percentage: 19, Inclusive: true, Filing: stripe.FileMonthly, DueDay: 10},
//	)
func NewTaxTable(regions ...TaxRegion) (*TaxTable, error) {
	t := &TaxTable{byCode: map[string]TaxRegion{}, hasStates: map[string]bool{}}
	for _, r := range regions {
		r.Country, r.State = normalizeRegion(r.Country, r.State)
		if err := r.validate(); err != nil {
			return nil, fmt.Errorf("stripe: tax region %s: %w", r.Code(), err)
		}
		if _, dup := t.byCode[r.Code()]; dup {
			return nil, fmt.Errorf("stripe: tax region %s is listed twice", r.Code())
		}
		t.byCode[r.Code()] = r
		t.regions = append(t.regions, r)
		if r.State != "" {
			t.hasStates[r.Country] = true
		}
	}
	for _, r := range t.regions {
		country, ok := t.byCode[r.Country]
		if ok && r.State != "" && !r.ReplacesCountry && country.Inclusive != r.Inclusive {
			return nil, fmt.Errorf("stripe: tax region %s adds to %s, so both must have the same Inclusive", r.Code(), r.Country)
		}
	}
	return t, nil
}

// Regions returns the table's rows in the order they were given.
func (t *TaxTable) Regions() []TaxRegion { return append([]TaxRegion(nil), t.regions...) }

// Match returns the regions whose tax applies to an address: none if you do
// not collect tax there, two when a state tax adds to a country-wide one. It
// returns ErrTaxLocation when the address is missing a part that matters.
func (t *TaxTable) Match(addr Address) ([]TaxRegion, error) {
	country, state := normalizeRegion(addr.Country, addr.State)
	if len(country) != 2 {
		return nil, fmt.Errorf("%w: country is %q, want a two-letter code", ErrTaxLocation, addr.Country)
	}
	if t.hasStates[country] && !isStateCode(state) {
		return nil, fmt.Errorf("%w: state in %s is %q, want a code such as \"CA\"", ErrTaxLocation, country, addr.State)
	}
	var out []TaxRegion
	var stateRow TaxRegion
	hasState := false
	if state != "" {
		stateRow, hasState = t.byCode[country+"-"+state]
	}
	if row, ok := t.byCode[country]; ok && !(hasState && stateRow.ReplacesCountry) {
		out = append(out, row)
	}
	if hasState {
		out = append(out, stateRow)
	}
	return out, nil
}

// TaxLine is one tax within a TaxCalculation.
type TaxLine struct {
	Region TaxRegion
	Amount int64 // minor units.
}

// TaxCalculation is the result of applying a TaxTable to an amount. All
// amounts are in minor units and Subtotal + Tax always equals Total.
type TaxCalculation struct {
	Subtotal int64 // the amount without tax.
	Tax      int64
	Total    int64 // what the customer pays.
	Lines    []TaxLine
	// Exempt is true when no tax was applied because the customer is marked
	// tax exempt or reverse charge in Stripe.
	Exempt bool
}

// Calculate works out the tax on amount (minor units, see Dollars) for a
// customer at addr. With Inclusive regions the tax is taken out of amount,
// otherwise it is added on top.
//
// Use it to show prices. Stripe rounds per line item, so what it charges on a
// cart with several lines can differ by a minor unit.
func (t *TaxTable) Calculate(addr Address, amount int64) (TaxCalculation, error) {
	if amount < 0 {
		return TaxCalculation{}, fmt.Errorf("stripe: Calculate requires a non-negative amount")
	}
	regions, err := t.Match(addr)
	if err != nil {
		return TaxCalculation{}, err
	}
	calc := TaxCalculation{Subtotal: amount, Total: amount}

	// NewTaxTable guarantees that rows applying together share Inclusive.
	base := taxUnitsWhole
	inclusive := len(regions) > 0 && regions[0].Inclusive
	if inclusive {
		for _, r := range regions {
			base += taxUnits(r.Percentage)
		}
	}
	for _, r := range regions {
		tax := mulDiv(amount, taxUnits(r.Percentage), base)
		calc.Lines = append(calc.Lines, TaxLine{Region: r, Amount: tax})
		calc.Tax += tax
	}
	if inclusive {
		calc.Subtotal = amount - calc.Tax
	} else {
		calc.Total = amount + calc.Tax
	}
	return calc, nil
}

// Percentages are handled as integers of 0.0001% so amounts never go through
// floating point.
const (
	taxUnitsPerPercent       = 10_000
	taxUnitsWhole      int64 = 100 * taxUnitsPerPercent
)

func taxUnits(percentage float64) int64 { return int64(math.Round(percentage * taxUnitsPerPercent)) }

// mulDiv returns a*b/c rounded half up, without overflowing on the
// intermediate product. It returns 0 when c is not positive.
func mulDiv(a, b, c int64) int64 {
	if c <= 0 {
		return 0
	}
	n := new(big.Int).Mul(big.NewInt(a), big.NewInt(b))
	n.Add(n, big.NewInt(c/2))
	return n.Div(n, big.NewInt(c)).Int64()
}

// normalizeRegion upper-cases the codes and turns a full ISO 3166-2 state
// ("US-CA") into its short form ("CA").
func normalizeRegion(country, state string) (string, string) {
	country = strings.ToUpper(strings.TrimSpace(country))
	state = strings.ToUpper(strings.TrimSpace(state))
	return country, strings.TrimPrefix(state, country+"-")
}

// isStateCode reports whether s looks like an ISO 3166-2 subdivision code
// rather than empty or a spelled-out name.
func isStateCode(s string) bool {
	if len(s) < 1 || len(s) > 3 {
		return false
	}
	for _, c := range s {
		if (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}
