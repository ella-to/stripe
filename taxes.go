package stripe

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	sgo "github.com/stripe/stripe-go/v87"
)

const (
	// taxLookback is how long before a reporting period an invoice or Checkout
	// session may have been created and still be found when it is paid within
	// the period. Stripe can only list them by creation date.
	taxLookback = 90 * 24 * time.Hour
	// taxCheckInterval is how often Run looks for periods that have closed.
	taxCheckInterval = time.Hour
)

// Taxes charges the taxes of a TaxTable through Stripe, adds up what was
// collected, and tells you when a return has to be filed. Create one with
// Client.Taxes. It is safe for concurrent use.
//
// Collected amounts are read back from Stripe, so there is no ledger to store
// and no webhook to miss.
type Taxes struct {
	client *Client
	table  *TaxTable
	store  TaxFilingStore
	loc    *time.Location

	rateMu  sync.Mutex
	rateIDs map[string]string // region code -> Stripe tax rate id.

	mu       sync.Mutex // guards onFiling and serialises NotifyDue.
	onFiling func(ctx context.Context, f TaxFiling) error
}

// TaxesOption customises Taxes.
type TaxesOption func(*Taxes)

// WithTaxFilingStore sets where Taxes remembers which filings were already
// notified. The default keeps them in memory, so a restart notifies again.
func WithTaxFilingStore(s TaxFilingStore) TaxesOption {
	return func(t *Taxes) { t.store = s }
}

// WithTaxTimeZone sets the time zone in which filing periods start and end.
// Defaults to UTC.
func WithTaxTimeZone(loc *time.Location) TaxesOption {
	return func(t *Taxes) { t.loc = loc }
}

// Taxes returns a Taxes for the given table. Scope the client with ForAccount
// first to handle the taxes of a connected account.
func (c *Client) Taxes(table *TaxTable, opts ...TaxesOption) *Taxes {
	t := &Taxes{
		client:  c,
		table:   table,
		store:   &memoryFilingStore{seen: map[string]bool{}},
		loc:     time.UTC,
		rateIDs: map[string]string{},
	}
	for _, o := range opts {
		o(t)
	}
	return t
}

// --- Charging --------------------------------------------------------------

// Calculate works out the tax on amount (minor units) for a Stripe customer,
// using their shipping address or, without one, their billing address (see
// CreateCustomerParams.Address). Customers marked tax exempt or reverse charge
// pay no tax. See TaxTable.Calculate when you only have an address.
func (t *Taxes) Calculate(ctx context.Context, customerID string, amount int64) (TaxCalculation, error) {
	cus, err := t.client.GetCustomer(ctx, customerID)
	if err != nil {
		return TaxCalculation{}, err
	}
	if customerPaysNoTax(cus) {
		return TaxCalculation{Subtotal: amount, Total: amount, Exempt: true}, nil
	}
	return t.table.Calculate(customerTaxAddress(cus), amount)
}

// RatesFor returns the ids of the Stripe tax rates that apply to a customer,
// creating them in Stripe the first time they are needed. Pass them to
// Cart.WithTaxRates, SubscribeParams.TaxRateIDs or
// SubscriptionCheckoutParams.TaxRateIDs. The result is empty when you do not
// collect tax where the customer lives, or when the customer is exempt.
func (t *Taxes) RatesFor(ctx context.Context, customerID string) ([]string, error) {
	cus, err := t.client.GetCustomer(ctx, customerID)
	if err != nil {
		return nil, err
	}
	if customerPaysNoTax(cus) {
		return nil, nil
	}
	return t.RatesForAddress(ctx, customerTaxAddress(cus))
}

// RatesForAddress is RatesFor for a buyer who is not a Stripe customer yet.
func (t *Taxes) RatesForAddress(ctx context.Context, addr Address) ([]string, error) {
	regions, err := t.table.Match(addr)
	if err != nil || len(regions) == 0 {
		return nil, err
	}
	t.rateMu.Lock()
	defer t.rateMu.Unlock()

	missing := slices.ContainsFunc(regions, func(r TaxRegion) bool { return t.rateIDs[r.Code()] == "" })
	if missing {
		if err := t.ensureRates(ctx, regions); err != nil {
			return nil, err
		}
	}
	ids := make([]string, len(regions))
	for i, r := range regions {
		ids[i] = t.rateIDs[r.Code()]
	}
	return ids, nil
}

// ensureRates fills rateIDs for regions, reusing active Stripe tax rates that
// match exactly. The caller holds rateMu.
func (t *Taxes) ensureRates(ctx context.Context, regions []TaxRegion) error {
	existing, err := t.client.ListTaxRates(ctx, true)
	if err != nil {
		return err
	}
	for _, r := range regions {
		i := slices.IndexFunc(existing, func(tr *TaxRate) bool {
			return tr.Country == r.Country && tr.State == r.State && tr.DisplayName == r.Name &&
				tr.Inclusive == r.Inclusive && taxUnits(tr.Percentage) == taxUnits(r.Percentage)
		})
		if i >= 0 {
			t.rateIDs[r.Code()] = existing[i].ID
			continue
		}
		created, err := t.client.CreateTaxRate(ctx, TaxRateParams{
			DisplayName: r.Name, Percentage: r.Percentage, Inclusive: r.Inclusive,
			Country: r.Country, State: r.State, Jurisdiction: r.Code(), TaxType: r.TaxType,
		})
		if err != nil {
			return fmt.Errorf("stripe: create tax rate for %s: %w", r.Code(), err)
		}
		t.rateIDs[r.Code()] = created.ID
	}
	return nil
}

func customerPaysNoTax(cus *Customer) bool {
	return cus.TaxExempt == TaxExempt || cus.TaxExempt == TaxReverseCharge
}

func customerTaxAddress(cus *Customer) Address {
	if cus.Shipping != nil && cus.Shipping.Address != nil && cus.Shipping.Address.Country != "" {
		return *cus.Shipping.Address
	}
	if cus.Address != nil {
		return *cus.Address
	}
	return Address{}
}

// --- Reporting -------------------------------------------------------------

// TaxTotal is the tax of one currency within a region and period. Amounts are
// in minor units.
type TaxTotal struct {
	Currency  string // lower case, e.g. "usd".
	Taxable   int64  // sales the tax was charged on, without tax, less refunds.
	Collected int64  // tax charged to customers.
	Refunded  int64  // tax given back through refunds and credit notes.
}

// Owed is the tax to hand over: Collected less Refunded. It is negative when
// more was refunded than collected in the period.
func (t TaxTotal) Owed() int64 { return t.Collected - t.Refunded }

// TaxSummary is the tax collected for one region in a Report.
type TaxSummary struct {
	Region TaxRegion
	// Listed is false when tax was collected for a region that is not in your
	// TaxTable. Region then has only the Country and State known to Stripe,
	// both empty if the tax rate has none. You are never notified about these.
	Listed bool
	Totals []TaxTotal // one per currency; empty when there were no sales.
}

// Report adds up the tax Stripe collected from paid Checkout sessions and
// invoices between from (inclusive) and to (exclusive). It has an entry for
// every region in the table, followed by any other region tax was charged for.
//
// A payment counts on the day it was paid and a refund on the day it was made.
// Both manual tax rates and Stripe Tax are included. The tax in a refund is
// proportional to the amount refunded, unless a credit note states it exactly.
//
// Not included: payments made more than 90 days after their invoice was
// created, lost disputes, and tax you charge outside of Checkout and invoices
// (e.g. with ChargeCustomer).
func (t *Taxes) Report(ctx context.Context, from, to time.Time) ([]TaxSummary, error) {
	r := &taxReport{
		Taxes: t, ctx: ctx, from: from.Unix(), to: to.Unix(),
		payments: map[string]*taxedPayment{}, rates: map[string]*TaxRate{},
		totals: map[string]map[string]*TaxTotal{}, unlisted: map[string]TaxRegion{},
	}
	for _, step := range []func() error{r.addSessions, r.addInvoices, r.addCreditNotes, r.addRefunds} {
		if err := step(); err != nil {
			return nil, fmt.Errorf("stripe: tax report: %w", err)
		}
	}
	return r.summaries(), nil
}

// taxReport is the working state of one Report call.
type taxReport struct {
	*Taxes
	ctx      context.Context
	from, to int64

	payments map[string]*taxedPayment // by payment intent id; nil = no tax in it.
	rates    map[string]*TaxRate      // by id.
	totals   map[string]map[string]*TaxTotal
	unlisted map[string]TaxRegion
}

// taxedPayment is the tax part of a Checkout session or invoice.
type taxedPayment struct {
	invoiceID string // empty for sessions without an invoice.
	currency  string
	total     int64 // amount charged, tax included.
	taxes     []taxAmount
}

type taxAmount struct {
	region  string // region code.
	amount  int64
	taxable int64
}

func (r *taxReport) covers(unix int64) bool { return unix >= r.from && unix < r.to }

// createdRange selects objects that may have been paid within the period.
func (r *taxReport) createdRange() *sgo.RangeQueryParams {
	return &sgo.RangeQueryParams{
		GreaterThanOrEqual: max(r.from-int64(taxLookback/time.Second), 1),
		LesserThan:         r.to,
	}
}

func (r *taxReport) addSessions() error {
	params := &sgo.CheckoutSessionListParams{CreatedRange: r.createdRange(), Status: String("complete")}
	params.Limit = Int64(100)
	params.AddExpand("data.total_details.breakdown")
	params.AddExpand("data.payment_intent.latest_charge")
	r.client.prepList(&params.ListParams)
	for cs, err := range r.client.api.V1CheckoutSessions.List(r.ctx, params).All(r.ctx) {
		if err != nil {
			return err
		}
		if !sessionHasOwnTax(cs) {
			continue
		}
		paidAt := cs.Created
		if pi := cs.PaymentIntent; pi != nil && pi.LatestCharge != nil && pi.LatestCharge.Created > 0 {
			paidAt = pi.LatestCharge.Created
		}
		p, err := r.sessionPayment(cs)
		if err != nil {
			return err
		}
		if cs.PaymentIntent != nil {
			r.payments[cs.PaymentIntent.ID] = p
		}
		if r.covers(paidAt) {
			r.collect(p)
		}
	}
	return nil
}

// sessionHasOwnTax reports whether a session's tax must be read from the
// session. Subscriptions and sessions with an invoice are counted through the
// invoice, and for Managed Payments Stripe files the tax, not you.
func sessionHasOwnTax(cs *CheckoutSession) bool {
	return cs.Mode == sgo.CheckoutSessionModePayment &&
		cs.PaymentStatus == sgo.CheckoutSessionPaymentStatusPaid &&
		cs.Invoice == nil &&
		(cs.ManagedPayments == nil || !cs.ManagedPayments.Enabled)
}

func (r *taxReport) sessionPayment(cs *CheckoutSession) (*taxedPayment, error) {
	p := &taxedPayment{currency: string(cs.Currency), total: cs.AmountTotal}
	if cs.TotalDetails == nil {
		return p, nil
	}
	if cs.TotalDetails.Breakdown == nil && cs.TotalDetails.AmountTax > 0 {
		params := &sgo.CheckoutSessionRetrieveParams{}
		params.AddExpand("total_details.breakdown")
		r.client.prep(&params.Params)
		full, err := r.client.api.V1CheckoutSessions.Retrieve(r.ctx, cs.ID, params)
		if err != nil {
			return nil, err
		}
		cs = full
		if cs.TotalDetails == nil || cs.TotalDetails.Breakdown == nil {
			return nil, fmt.Errorf("session %s has tax but no breakdown", cs.ID)
		}
	}
	if cs.TotalDetails.Breakdown == nil {
		return p, nil
	}
	for _, tax := range cs.TotalDetails.Breakdown.Taxes {
		if err := r.addTax(p, tax.Rate, tax.Amount, tax.TaxableAmount); err != nil {
			return nil, err
		}
	}
	return p, nil
}

func (r *taxReport) addInvoices() error {
	params := &sgo.InvoiceListParams{CreatedRange: r.createdRange(), Status: String("paid")}
	params.Limit = Int64(100)
	params.AddExpand("data.payments")
	r.client.prepList(&params.ListParams)
	for inv, err := range r.client.api.V1Invoices.List(r.ctx, params).All(r.ctx) {
		if err != nil {
			return err
		}
		p, err := r.invoicePayment(inv)
		if err != nil {
			return err
		}
		if inv.Payments != nil {
			for _, ip := range inv.Payments.Data {
				if ip.Payment != nil && ip.Payment.PaymentIntent != nil {
					r.payments[ip.Payment.PaymentIntent.ID] = p
				}
			}
		}
		if r.covers(invoicePaidAt(inv)) {
			r.collect(p)
		}
	}
	return nil
}

func invoicePaidAt(inv *Invoice) int64 {
	if inv.StatusTransitions != nil && inv.StatusTransitions.PaidAt > 0 {
		return inv.StatusTransitions.PaidAt
	}
	return inv.Created
}

func (r *taxReport) invoicePayment(inv *Invoice) (*taxedPayment, error) {
	p := &taxedPayment{invoiceID: inv.ID, currency: string(inv.Currency), total: inv.Total}
	for _, tax := range inv.TotalTaxes {
		var rate *TaxRate
		if tax.TaxRateDetails != nil {
			rate = tax.TaxRateDetails.TaxRate
		}
		if err := r.addTax(p, rate, tax.Amount, tax.TaxableAmount); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// addCreditNotes subtracts the part of credit notes that was not paid out as a
// refund, e.g. credited to the customer's balance. addRefunds does the rest.
func (r *taxReport) addCreditNotes() error {
	params := &sgo.CreditNoteListParams{CreatedRange: r.createdRange()}
	params.Limit = Int64(100)
	params.AddExpand("data.invoice")
	r.client.prepList(&params.ListParams)
	for cn, err := range r.client.api.V1CreditNotes.List(r.ctx, params).All(r.ctx) {
		if err != nil {
			return err
		}
		if cn.Status != sgo.CreditNoteStatusIssued || cn.Invoice == nil || cn.Invoice.Status != sgo.InvoiceStatusPaid {
			continue
		}
		// The tax only counted once the invoice was paid, so neither does the credit.
		if !r.covers(max(cn.Created, invoicePaidAt(cn.Invoice))) {
			continue
		}
		credited := cn.Total
		for _, ref := range cn.Refunds {
			credited -= ref.AmountRefunded
		}
		p, err := r.creditNotePayment(cn)
		if err != nil {
			return err
		}
		r.refund(p, credited)
	}
	return nil
}

func (r *taxReport) creditNotePayment(cn *sgo.CreditNote) (*taxedPayment, error) {
	p := &taxedPayment{currency: string(cn.Currency), total: cn.Total}
	for _, tax := range cn.TotalTaxes {
		var rate *TaxRate
		if tax.TaxRateDetails != nil {
			rate = tax.TaxRateDetails.TaxRate
		}
		if err := r.addTax(p, rate, tax.Amount, tax.TaxableAmount); err != nil {
			return nil, err
		}
	}
	return p, nil
}

func (r *taxReport) addRefunds() error {
	params := &sgo.RefundListParams{CreatedRange: &sgo.RangeQueryParams{GreaterThanOrEqual: r.from, LesserThan: r.to}}
	params.Limit = Int64(100)
	r.client.prepList(&params.ListParams)
	for ref, err := range r.client.api.V1Refunds.List(r.ctx, params).All(r.ctx) {
		if err != nil {
			return err
		}
		if ref.PaymentIntent == nil || ref.Status == sgo.RefundStatusFailed || ref.Status == sgo.RefundStatusCanceled {
			continue
		}
		p, err := r.findPayment(ref.PaymentIntent.ID)
		if err != nil {
			return err
		}
		if p == nil || len(p.taxes) == 0 {
			continue
		}
		if p.invoiceID != "" {
			cn, err := r.refundCreditNote(p.invoiceID, ref.ID)
			if err != nil {
				return err
			}
			if cn != nil {
				p = cn
			}
		}
		r.refund(p, ref.Amount)
	}
	return nil
}

// refundCreditNote returns the credit note a refund belongs to, if any. It
// says exactly how much of the refund was tax.
func (r *taxReport) refundCreditNote(invoiceID, refundID string) (*taxedPayment, error) {
	params := &sgo.CreditNoteListParams{Invoice: String(invoiceID)}
	r.client.prepList(&params.ListParams)
	for cn, err := range r.client.api.V1CreditNotes.List(r.ctx, params).All(r.ctx) {
		if err != nil {
			return nil, err
		}
		if cn.Status != sgo.CreditNoteStatusIssued {
			continue
		}
		for _, ref := range cn.Refunds {
			if ref.Refund != nil && ref.Refund.ID == refundID {
				return r.creditNotePayment(cn)
			}
		}
	}
	return nil, nil
}

// findPayment returns the taxed payment behind a payment intent, or nil when
// it did not come from a Checkout session or invoice of yours.
func (r *taxReport) findPayment(paymentIntentID string) (*taxedPayment, error) {
	if p, ok := r.payments[paymentIntentID]; ok {
		return p, nil
	}
	p, err := r.lookupPayment(paymentIntentID)
	if err != nil {
		return nil, err
	}
	r.payments[paymentIntentID] = p
	return p, nil
}

func (r *taxReport) lookupPayment(paymentIntentID string) (*taxedPayment, error) {
	sessions := &sgo.CheckoutSessionListParams{PaymentIntent: String(paymentIntentID)}
	sessions.AddExpand("data.total_details.breakdown")
	r.client.prepList(&sessions.ListParams)
	for cs, err := range r.client.api.V1CheckoutSessions.List(r.ctx, sessions).All(r.ctx) {
		if err != nil {
			return nil, err
		}
		if sessionHasOwnTax(cs) {
			return r.sessionPayment(cs)
		}
	}

	invoices := &sgo.InvoicePaymentListParams{Payment: &sgo.InvoicePaymentListPaymentParams{
		Type: String("payment_intent"), PaymentIntent: String(paymentIntentID),
	}}
	invoices.AddExpand("data.invoice")
	r.client.prepList(&invoices.ListParams)
	for ip, err := range r.client.api.V1InvoicePayments.List(r.ctx, invoices).All(r.ctx) {
		if err != nil {
			return nil, err
		}
		if ip.Invoice != nil && ip.Invoice.Status == sgo.InvoiceStatusPaid {
			return r.invoicePayment(ip.Invoice)
		}
	}
	return nil, nil
}

// addTax appends one tax to p, attributed to the region of its rate.
func (r *taxReport) addTax(p *taxedPayment, rate *TaxRate, amount, taxable int64) error {
	if amount == 0 && taxable == 0 {
		return nil
	}
	rate, err := r.fullRate(rate)
	if err != nil {
		return err
	}
	if taxable == 0 && rate != nil {
		// Stripe does not always report the base: derive it from the rate.
		taxable = mulDiv(amount, taxUnitsWhole, taxUnits(rate.Percentage))
	}
	p.taxes = append(p.taxes, taxAmount{region: r.regionOf(rate), amount: amount, taxable: taxable})
	return nil
}

// fullRate loads a tax rate that Stripe returned as a bare id.
func (r *taxReport) fullRate(rate *TaxRate) (*TaxRate, error) {
	if rate == nil || rate.ID == "" || rate.Object != "" {
		return rate, nil
	}
	if full, ok := r.rates[rate.ID]; ok {
		return full, nil
	}
	params := &sgo.TaxRateRetrieveParams{}
	r.client.prep(&params.Params)
	full, err := r.client.api.V1TaxRates.Retrieve(r.ctx, rate.ID, params)
	if err != nil {
		return nil, err
	}
	r.rates[rate.ID] = full
	return full, nil
}

// regionOf returns the code of the region a rate belongs to: the table's row
// for its state, else the one for its country, else an unlisted region.
func (r *taxReport) regionOf(rate *TaxRate) string {
	var region TaxRegion
	if rate != nil {
		region.Country, region.State = normalizeRegion(rate.Country, rate.State)
		if rate.JurisdictionLevel == sgo.TaxRateJurisdictionLevelCountry {
			region.State = ""
		}
	}
	for _, code := range []string{region.Code(), region.Country} {
		if _, ok := r.table.byCode[code]; ok {
			return code
		}
	}
	r.unlisted[region.Code()] = region
	return region.Code()
}

func (r *taxReport) total(region, currency string) *TaxTotal {
	if r.totals[region] == nil {
		r.totals[region] = map[string]*TaxTotal{}
	}
	tot := r.totals[region][currency]
	if tot == nil {
		tot = &TaxTotal{Currency: currency}
		r.totals[region][currency] = tot
	}
	return tot
}

func (r *taxReport) collect(p *taxedPayment) {
	for _, tax := range p.taxes {
		tot := r.total(tax.region, p.currency)
		tot.Collected += tax.amount
		tot.Taxable += tax.taxable
	}
}

// refund subtracts the share of p's tax contained in amount.
func (r *taxReport) refund(p *taxedPayment, amount int64) {
	if amount <= 0 {
		return
	}
	for _, tax := range p.taxes {
		tot := r.total(tax.region, p.currency)
		tot.Refunded += mulDiv(tax.amount, amount, p.total)
		tot.Taxable -= mulDiv(tax.taxable, amount, p.total)
	}
}

func (r *taxReport) summaries() []TaxSummary {
	var out []TaxSummary
	add := func(region TaxRegion, listed bool) {
		s := TaxSummary{Region: region, Listed: listed}
		for _, tot := range r.totals[region.Code()] {
			s.Totals = append(s.Totals, *tot)
		}
		slices.SortFunc(s.Totals, func(a, b TaxTotal) int { return strings.Compare(a.Currency, b.Currency) })
		if listed || len(s.Totals) > 0 {
			out = append(out, s)
		}
	}
	for _, region := range r.table.regions {
		add(region, true)
	}
	others := make([]TaxRegion, 0, len(r.unlisted))
	for _, region := range r.unlisted {
		others = append(others, region)
	}
	slices.SortFunc(others, func(a, b TaxRegion) int { return strings.Compare(a.Code(), b.Code()) })
	for _, region := range others {
		add(region, false)
	}
	return out
}

// --- Filing ----------------------------------------------------------------

// TaxFiling is a tax return you have to file: one region, one closed period.
type TaxFiling struct {
	// ID is stable for a region and period, e.g. "US-CA/2026-07-01/2026-09-30".
	// Use it as a unique key to avoid handling the same filing twice.
	ID          string
	Region      TaxRegion
	PeriodStart time.Time
	PeriodEnd   time.Time // exclusive: the first instant after the period.
	DueDate     time.Time // zero when the region has no DueDay.
	// Totals has one entry per currency. It is empty when nothing was sold;
	// many authorities still expect a return for zero.
	Totals []TaxTotal
}

// Owed returns the tax to pay in a currency, in minor units.
func (f TaxFiling) Owed(currency string) int64 {
	for _, t := range f.Totals {
		if strings.EqualFold(t.Currency, currency) {
			return t.Owed()
		}
	}
	return 0
}

// Guide describes the filing in plain text, ready to be sent as an email or
// chat message: what to file, for which period, by when, the amounts, and the
// region's HowToFile.
func (f TaxFiling) Guide() string {
	const day = "2006-01-02"
	var b strings.Builder
	fmt.Fprintf(&b, "File %s for %s\n", f.Region.Name, f.Region.Code())
	fmt.Fprintf(&b, "Period: %s to %s\n", f.PeriodStart.Format(day), f.PeriodEnd.AddDate(0, 0, -1).Format(day))
	if f.DueDate.IsZero() {
		b.WriteString("Due: check the deadline with the tax authority\n")
	} else {
		fmt.Fprintf(&b, "Due: %s\n", f.DueDate.Format(day))
	}
	if len(f.Totals) == 0 {
		b.WriteString("No tax was collected. You may still have to file a return for zero.\n")
	}
	for _, t := range f.Totals {
		cur := strings.ToUpper(t.Currency)
		fmt.Fprintf(&b, "%s: taxable sales %s, tax collected %s, tax refunded %s, to pay %s\n", cur,
			formatMinor(t.Taxable, cur), formatMinor(t.Collected, cur), formatMinor(t.Refunded, cur), formatMinor(t.Owed(), cur))
	}
	if f.Region.HowToFile != "" {
		fmt.Fprintf(&b, "How to file: %s\n", f.Region.HowToFile)
	}
	return b.String()
}

// TaxFilingStore remembers which filings were notified, by TaxFiling.ID. Back
// it with your database so restarts and other instances do not notify again.
type TaxFilingStore interface {
	IsNotified(ctx context.Context, filingID string) (bool, error)
	MarkNotified(ctx context.Context, filingID string) error
}

// OnFiling registers the function that is called when a filing period closes,
// replacing any earlier one. When it returns an error it is called again for
// the same filing on the next check, so it should tolerate repeats.
//
//	taxes.OnFiling(func(ctx context.Context, f stripe.TaxFiling) error {
//	    return email(ctx, "Tax due: "+f.Region.Code(), f.Guide())
//	})
func (t *Taxes) OnFiling(fn func(ctx context.Context, f TaxFiling) error) {
	t.mu.Lock()
	t.onFiling = fn
	t.mu.Unlock()
}

// NotifyDue calls the OnFiling function for every filing period that has
// closed by now and was not notified yet. Call it from a daily cron job, or
// use Run. One failing filing does not hold back the others; their errors are
// joined.
func (t *Taxes) NotifyDue(ctx context.Context, now time.Time) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.onFiling == nil {
		return fmt.Errorf("stripe: NotifyDue requires a function registered with OnFiling")
	}

	// Regions often share a period, so each one is only read from Stripe once.
	type period struct{ start, end int64 }
	reports := map[period]map[string][]TaxTotal{}

	var errs []error
	for _, region := range t.table.regions {
		for _, f := range t.closedFilings(region, now) {
			done, err := t.store.IsNotified(ctx, f.ID)
			if err != nil {
				errs = append(errs, fmt.Errorf("stripe: tax filing %s: %w", f.ID, err))
				continue
			}
			if done {
				continue
			}
			key := period{f.PeriodStart.Unix(), f.PeriodEnd.Unix()}
			if reports[key] == nil {
				totals, err := t.filingTotals(ctx, f.PeriodStart, f.PeriodEnd)
				if err != nil {
					return errors.Join(append(errs, err)...)
				}
				reports[key] = totals
			}
			f.Totals = slices.Clone(reports[key][region.Code()])
			err = t.onFiling(ctx, f)
			if err == nil {
				err = t.store.MarkNotified(ctx, f.ID)
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("stripe: tax filing %s: %w", f.ID, err))
			}
		}
	}
	return errors.Join(errs...)
}

// filingTotals reports a period by region code, and warns about tax collected
// for regions that nobody will be notified about.
func (t *Taxes) filingTotals(ctx context.Context, start, end time.Time) (map[string][]TaxTotal, error) {
	summaries, err := t.Report(ctx, start, end)
	if err != nil {
		return nil, err
	}
	out := map[string][]TaxTotal{}
	for _, s := range summaries {
		if !s.Listed {
			t.client.log().Warn("stripe: tax collected for a region that is not in the tax table",
				"region", s.Region.Code(), "from", start, "to", end, "totals", s.Totals)
			continue
		}
		out[s.Region.Code()] = s.Totals
	}
	return out, nil
}

// closedFilings returns the filings (without totals) for the region's periods
// that ended by now, oldest first. See TaxRegion.Since for how far back it goes.
func (t *Taxes) closedFilings(region TaxRegion, now time.Time) []TaxFiling {
	var out []TaxFiling
	current, _ := region.periodAt(now.In(t.loc))
	for {
		start, end := region.periodAt(current.AddDate(0, 0, -1))
		if !region.Since.IsZero() && !end.After(region.Since) {
			break
		}
		out = append(out, TaxFiling{
			ID:     fmt.Sprintf("%s/%s/%s", region.Code(), start.Format(time.DateOnly), end.AddDate(0, 0, -1).Format(time.DateOnly)),
			Region: region, PeriodStart: start, PeriodEnd: end, DueDate: region.dueDate(end),
		})
		if region.Since.IsZero() {
			break
		}
		current = start
	}
	slices.Reverse(out)
	return out
}

// Run calls NotifyDue now and then every hour until ctx is cancelled. Failures
// are logged with the client's logger and retried on the next check. Stripe is
// only contacted when a period has closed. Start it in its own goroutine:
//
//	go taxes.Run(ctx)
func (t *Taxes) Run(ctx context.Context) error {
	ticker := time.NewTicker(taxCheckInterval)
	defer ticker.Stop()
	for {
		if err := t.NotifyDue(ctx, time.Now()); err != nil && ctx.Err() == nil {
			t.client.log().Error("stripe: tax filing check failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

type memoryFilingStore struct {
	mu   sync.Mutex
	seen map[string]bool
}

func (s *memoryFilingStore) IsNotified(_ context.Context, id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seen[id], nil
}

func (s *memoryFilingStore) MarkNotified(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen[id] = true
	return nil
}

// formatMinor renders a minor-unit amount in major units, e.g. 1999 USD as
// "19.99" and 1999 JPY as "1999", following Stripe's list of currencies
// without two decimals.
func formatMinor(amount int64, currency string) string {
	decimals := 2
	switch currency {
	case "BIF", "CLP", "DJF", "GNF", "JPY", "KMF", "KRW", "MGA", "PYG", "RWF", "VND", "VUV", "XAF", "XOF", "XPF":
		decimals = 0
	case "BHD", "JOD", "KWD", "OMR", "TND":
		decimals = 3
	}
	sign := ""
	if amount < 0 {
		sign, amount = "-", -amount
	}
	s := fmt.Sprintf("%0*d", decimals+1, amount)
	if decimals == 0 {
		return sign + s
	}
	return sign + s[:len(s)-decimals] + "." + s[len(s)-decimals:]
}
