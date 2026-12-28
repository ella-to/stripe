package stripe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeStripe answers GETs from a map of path (or path?key=value for a filtered
// list) to objects, and records what was requested.
type fakeStripe struct {
	mu    sync.Mutex
	lists map[string][]map[string]any
	objs  map[string]map[string]any
	calls map[string]int
}

func newFakeStripe(t *testing.T) (*Client, *fakeStripe) {
	t.Helper()
	f := &fakeStripe{lists: map[string][]map[string]any{}, objs: map[string]map[string]any{}, calls: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		defer f.mu.Unlock()
		path := strings.TrimPrefix(r.URL.Path, "/v1/")
		f.calls[r.Method+" "+path]++
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": fmt.Sprintf("%s_new%d", path, f.calls["POST "+path])})
			return
		}
		if obj, ok := f.objs[path]; ok {
			_ = json.NewEncoder(w).Encode(obj)
			return
		}
		for _, filter := range []string{"payment_intent", "payment[payment_intent]", "invoice"} {
			if v := r.Form.Get(filter); v != "" {
				path += "?" + filter + "=" + v
			}
		}
		data := []map[string]any{}
		for _, obj := range f.lists[path] {
			// Honour the created filter, like Stripe does.
			created := fmt.Sprint(obj["created"])
			if gte := r.Form.Get("created[gte]"); gte != "" && created < gte {
				continue
			}
			if lt := r.Form.Get("created[lt]"); lt != "" && created >= lt {
				continue
			}
			data = append(data, obj)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "has_more": false, "data": data})
	}))
	t.Cleanup(srv.Close)
	return newTestClient(srv.URL), f
}

type obj = map[string]any

func unixDate(s string) int64 {
	d, err := time.Parse(time.DateOnly, s)
	if err != nil {
		panic(err)
	}
	return d.Unix()
}

func rateObj(id, country, state string, pct float64) obj {
	return obj{"id": id, "object": "tax_rate", "country": country, "state": state, "percentage": pct, "display_name": "Tax", "active": true}
}

// sessionObj is a one-off Checkout payment with a single tax.
func sessionObj(id, pi, paid string, total, tax int64, rate obj) obj {
	return obj{
		"id": id, "object": "checkout.session", "mode": "payment", "payment_status": "paid",
		"created": unixDate(paid), "currency": "usd", "amount_total": total,
		"payment_intent": obj{"id": pi, "object": "payment_intent", "latest_charge": obj{"id": "ch_" + pi, "object": "charge", "created": unixDate(paid)}},
		"total_details":  obj{"amount_tax": tax, "breakdown": obj{"taxes": []obj{{"amount": tax, "rate": rate}}}},
	}
}

func invoiceObj(id, pi, created, paid string, total, tax int64, rateID string) obj {
	return obj{
		"id": id, "object": "invoice", "status": "paid", "currency": "usd", "total": total,
		"created": unixDate(created), "status_transitions": obj{"paid_at": unixDate(paid)},
		"total_taxes": []obj{{"amount": tax, "taxable_amount": total - tax, "tax_rate_details": obj{"tax_rate": rateID}}},
		"payments":    obj{"object": "list", "data": []obj{{"id": "inpay_" + id, "payment": obj{"type": "payment_intent", "payment_intent": pi}}}},
	}
}

func refundObj(id, pi, created string, amount int64, status string) obj {
	return obj{"id": id, "object": "refund", "created": unixDate(created), "amount": amount, "currency": "usd", "payment_intent": pi, "status": status}
}

func q3(t *testing.T, taxes *Taxes) map[string][]TaxTotal {
	t.Helper()
	got, err := taxes.Report(context.Background(), time.Unix(unixDate("2026-07-01"), 0), time.Unix(unixDate("2026-10-01"), 0))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]TaxTotal{}
	for _, s := range got {
		out[s.Region.Code()] = s.Totals
	}
	return out
}

func wantTotals(t *testing.T, got []TaxTotal, want ...TaxTotal) {
	t.Helper()
	if len(got) == 0 && len(want) == 0 {
		return
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestTaxReport(t *testing.T) {
	client, f := newFakeStripe(t)
	ca := rateObj("txr_ca", "US", "CA", 10)
	f.objs["tax_rates/txr_de"] = rateObj("txr_de", "DE", "", 20)

	managed := sessionObj("cs_managed", "pi_managed", "2026-08-01", 1100, 100, ca)
	managed["managed_payments"] = obj{"enabled": true}
	withInvoice := sessionObj("cs_inv", "pi_inv", "2026-08-01", 1100, 100, ca)
	withInvoice["invoice"] = "in_1"
	unpaid := sessionObj("cs_unpaid", "pi_unpaid", "2026-08-01", 1100, 100, ca)
	unpaid["payment_status"] = "unpaid"
	eur := sessionObj("cs_eur", "pi_eur", "2026-09-30", 2200, 200, ca)
	eur["currency"] = "eur"
	f.lists["checkout/sessions"] = []obj{
		sessionObj("cs_1", "pi_1", "2026-07-01", 11000, 1000, ca),
		sessionObj("cs_before", "pi_before", "2026-06-30", 11000, 1000, ca),
		sessionObj("cs_tx", "pi_tx", "2026-08-02", 10500, 500, rateObj("txr_tx", "US", "TX", 5)),
		managed, withInvoice, unpaid, eur,
	}
	f.lists["invoices"] = []obj{
		invoiceObj("in_1", "pi_inv", "2026-08-01", "2026-08-01", 12000, 2000, "txr_de"),
		invoiceObj("in_late", "pi_late", "2026-06-20", "2026-07-05", 1200, 200, "txr_de"), // paid in Q3
		invoiceObj("in_next", "pi_next", "2026-09-29", "2026-10-02", 1200, 200, "txr_de"), // paid in Q4
	}
	f.lists["refunds"] = []obj{
		refundObj("re_1", "pi_1", "2026-07-10", 5500, "succeeded"),        // half of cs_1
		refundObj("re_failed", "pi_1", "2026-07-11", 5500, "failed"),      // money never left
		refundObj("re_old", "pi_before", "2026-07-02", 1100, "succeeded"), // sold in Q2, refunded in Q3
		refundObj("re_untaxed", "pi_other", "2026-07-02", 999, "succeeded"),
	}

	taxes := client.Taxes(testTaxTable(t,
		TaxRegion{Country: "US", State: "CA", Percentage: 10},
		TaxRegion{Country: "DE", Percentage: 20},
		TaxRegion{Country: "FR", Percentage: 20},
	))
	got := q3(t, taxes)
	wantTotals(t, got["US-CA"],
		TaxTotal{Currency: "eur", Taxable: 2000, Collected: 200},
		TaxTotal{Currency: "usd", Taxable: 10000 - 5000 - 1000, Collected: 1000, Refunded: 600})
	wantTotals(t, got["DE"], TaxTotal{Currency: "usd", Taxable: 11000, Collected: 2200})
	wantTotals(t, got["US-TX"], TaxTotal{Currency: "usd", Taxable: 10000, Collected: 500})
	if totals, ok := got["FR"]; !ok || len(totals) != 0 {
		t.Errorf("FR = %v, %v; want an empty entry", totals, ok)
	}
	if n := f.calls["GET tax_rates/txr_de"]; n != 1 {
		t.Errorf("tax rate fetched %d times, want 1", n)
	}
}

// The payment behind a refund can be older than anything the report lists.
func TestTaxReportRefundOfOldPayment(t *testing.T) {
	client, f := newFakeStripe(t)
	f.objs["tax_rates/txr_de"] = rateObj("txr_de", "DE", "", 20)
	f.lists["checkout/sessions?payment_intent=pi_cs"] = []obj{sessionObj("cs_old", "pi_cs", "2025-01-01", 1100, 100, rateObj("txr_ca", "US", "CA", 10))}
	f.lists["invoice_payments?payment[payment_intent]=pi_in"] = []obj{{"id": "inpay_1", "invoice": invoiceObj("in_old", "pi_in", "2025-01-01", "2025-01-01", 1200, 200, "txr_de")}}
	f.lists["refunds"] = []obj{
		refundObj("re_1", "pi_cs", "2026-07-10", 1100, "succeeded"),
		refundObj("re_2", "pi_in", "2026-07-10", 600, "succeeded"),
	}
	got := q3(t, client.Taxes(testTaxTable(t, TaxRegion{Country: "US", State: "CA", Percentage: 10}, TaxRegion{Country: "DE", Percentage: 20})))
	wantTotals(t, got["US-CA"], TaxTotal{Currency: "usd", Taxable: -1000, Refunded: 100})
	wantTotals(t, got["DE"], TaxTotal{Currency: "usd", Taxable: -500, Refunded: 100})
}

func TestTaxReportCreditNotes(t *testing.T) {
	client, f := newFakeStripe(t)
	f.objs["tax_rates/txr_de"] = rateObj("txr_de", "DE", "", 20)
	inv := invoiceObj("in_1", "pi_1", "2026-07-01", "2026-07-01", 12000, 2000, "txr_de")
	f.lists["invoices"] = []obj{inv}
	creditNote := func(id string, total, tax int64, refunds ...obj) obj {
		return obj{"id": id, "object": "credit_note", "status": "issued", "created": unixDate("2026-07-15"), "currency": "usd",
			"invoice": inv, "total": total, "refunds": refunds,
			"total_taxes": []obj{{"amount": tax, "taxable_amount": 0, "tax_rate_details": obj{"tax_rate": "txr_de"}}}}
	}
	// The customer sent a VAT id later: only the tax is refunded.
	refunded := creditNote("cn_1", 1500, 1500, obj{"amount_refunded": 1500, "refund": "re_1"})
	// Credited to the customer's balance: no refund object at all.
	credited := creditNote("cn_2", 600, 100)
	void := creditNote("cn_3", 600, 100)
	void["status"] = "void"
	f.lists["credit_notes"] = []obj{refunded, credited, void}
	f.lists["credit_notes?invoice=in_1"] = f.lists["credit_notes"]
	f.lists["refunds"] = []obj{refundObj("re_1", "pi_1", "2026-07-15", 1500, "succeeded")}

	got := q3(t, client.Taxes(testTaxTable(t, TaxRegion{Country: "DE", Percentage: 20})))["DE"]
	if len(got) != 1 || got[0].Collected != 2000 || got[0].Refunded != 1600 || got[0].Owed() != 400 {
		t.Errorf("got %+v, want 2000 collected, 1600 refunded", got)
	}
}

func TestTaxesForCustomer(t *testing.T) {
	client, f := newFakeStripe(t)
	ctx := context.Background()
	f.objs["customers/cus_qc"] = obj{"id": "cus_qc", "address": obj{"country": "CA", "state": "QC"}}
	f.objs["customers/cus_exempt"] = obj{"id": "cus_exempt", "address": obj{"country": "CA", "state": "QC"}, "tax_exempt": "reverse"}
	f.objs["customers/cus_ship"] = obj{"id": "cus_ship", "address": obj{"country": "CA", "state": "QC"}, "shipping": obj{"address": obj{"country": "US", "state": "NY"}}}
	f.objs["customers/cus_none"] = obj{"id": "cus_none"}
	f.lists["tax_rates"] = []obj{
		rateObj("txr_old", "CA", "", 6), // same region, outdated percentage
		rateObj("txr_gst", "CA", "", 5),
	}
	taxes := client.Taxes(testTaxTable(t, TaxRegion{Country: "CA", Percentage: 5}, TaxRegion{Country: "CA", State: "QC", Percentage: 9.975}))

	calc, err := taxes.Calculate(ctx, "cus_qc", 10000)
	if err != nil || calc.Tax != 1498 || calc.Exempt {
		t.Errorf("got %+v, %v", calc, err)
	}
	for range 2 {
		ids, err := taxes.RatesFor(ctx, "cus_qc")
		if want := []string{"txr_gst", "tax_rates_new1"}; err != nil || !reflect.DeepEqual(ids, want) {
			t.Errorf("RatesFor = %v, %v; want %v", ids, err, want)
		}
	}
	if f.calls["GET tax_rates"] != 1 || f.calls["POST tax_rates"] != 1 {
		t.Errorf("rates must be listed and created once, got %v", f.calls)
	}

	if calc, err := taxes.Calculate(ctx, "cus_exempt", 10000); err != nil || calc.Tax != 0 || calc.Total != 10000 || !calc.Exempt {
		t.Errorf("exempt: got %+v, %v", calc, err)
	}
	for _, id := range []string{"cus_exempt", "cus_ship"} {
		if ids, err := taxes.RatesFor(ctx, id); err != nil || len(ids) != 0 {
			t.Errorf("%s: got %v, %v; want no rates", id, ids, err)
		}
	}
	if _, err := taxes.RatesFor(ctx, "cus_none"); !errors.Is(err, ErrTaxLocation) {
		t.Errorf("no address: got %v, want ErrTaxLocation", err)
	}
}

func TestSubscriptionTaxRates(t *testing.T) {
	client, cs := newCaptureClient(t, `{"id":"x"}`)
	ctx := context.Background()
	if _, err := client.Subscribe(ctx, SubscribeParams{Customer: "cus_1", PriceID: "price_1", TaxRateIDs: []string{"txr_1"}}); err != nil {
		t.Fatal(err)
	}
	wantForm(t, cs.last(t).Form, "default_tax_rates[0]", "txr_1")

	p := SubscriptionCheckoutParams{PriceID: "price_1", SuccessURL: "a", CancelURL: "b", TaxRateIDs: []string{"txr_1"}}
	if _, err := client.CheckoutSubscription(ctx, p); err != nil {
		t.Fatal(err)
	}
	wantForm(t, cs.last(t).Form, "subscription_data[default_tax_rates][0]", "txr_1")
	p.AutomaticTax = true
	if _, err := client.CheckoutSubscription(ctx, p); err != nil {
		t.Fatal(err)
	}
	wantNoForm(t, cs.last(t).Form, "subscription_data[default_tax_rates][0]")
}

func TestNotifyDue(t *testing.T) {
	client, f := newFakeStripe(t)
	ctx := context.Background()
	f.lists["checkout/sessions"] = []obj{sessionObj("cs_1", "pi_1", "2026-08-01", 11000, 1000, rateObj("txr_ca", "US", "CA", 10))}
	taxes := client.Taxes(testTaxTable(t,
		TaxRegion{Country: "US", State: "CA", Percentage: 10, DueDay: 31, HowToFile: "https://example.test/file"},
		TaxRegion{Country: "DE", Percentage: 19, Filing: FileMonthly, Since: time.Unix(unixDate("2026-08-15"), 0)},
	))
	now := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	if err := taxes.NotifyDue(ctx, now); err == nil {
		t.Fatal("expected an error without a registered function")
	}

	var got []TaxFiling
	fail := "US-CA/2026-07-01/2026-09-30"
	taxes.OnFiling(func(_ context.Context, f TaxFiling) error {
		if f.ID == fail {
			return errors.New("smtp down")
		}
		got = append(got, f)
		return nil
	})
	if err := taxes.NotifyDue(ctx, now); err == nil || !strings.Contains(err.Error(), "smtp down") {
		t.Fatalf("got %v, want the function's error", err)
	}
	// The failure did not hold back Germany: every month since the registration.
	if len(got) != 2 || got[0].ID != "DE/2026-08-01/2026-08-31" || got[1].ID != "DE/2026-09-01/2026-09-30" {
		t.Fatalf("got %+v", got)
	}
	if len(got[0].Totals) != 0 || !strings.Contains(got[0].Guide(), "return for zero") || !strings.Contains(got[0].Guide(), "check the deadline") {
		t.Errorf("zero filing: %+v\n%s", got[0], got[0].Guide())
	}

	// Next check: only the failed filing is retried, then nothing is left.
	fail, got = "", nil
	if err := taxes.NotifyDue(ctx, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Owed("USD") != 1000 {
		t.Fatalf("got %+v", got)
	}
	want := `File Tax for US-CA
Period: 2026-07-01 to 2026-09-30
Due: 2026-10-31
USD: taxable sales 100.00, tax collected 10.00, tax refunded 0.00, to pay 10.00
How to file: https://example.test/file
`
	if g := got[0].Guide(); g != want {
		t.Errorf("guide:\n%s\nwant:\n%s", g, want)
	}
	calls := f.calls["GET invoices"]
	if err := taxes.NotifyDue(ctx, now.Add(2*time.Hour)); err != nil || len(got) != 1 {
		t.Fatalf("notified again: %v, %+v", err, got)
	}
	if f.calls["GET invoices"] != calls {
		t.Error("Stripe must not be contacted when nothing is due")
	}
}

func TestTaxesRunStops(t *testing.T) {
	client, _ := newFakeStripe(t)
	taxes := client.Taxes(testTaxTable(t, TaxRegion{Country: "DE", Percentage: 19}))
	ctx, cancel := context.WithCancel(context.Background())
	taxes.OnFiling(func(context.Context, TaxFiling) error { cancel(); return nil })
	if err := taxes.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}

func TestFormatMinor(t *testing.T) {
	for _, tc := range []struct {
		amount   int64
		currency string
		want     string
	}{{1999, "USD", "19.99"}, {5, "USD", "0.05"}, {-5, "USD", "-0.05"}, {1999, "JPY", "1999"}, {1999, "KWD", "1.999"}} {
		if got := formatMinor(tc.amount, tc.currency); got != tc.want {
			t.Errorf("%d %s = %q, want %q", tc.amount, tc.currency, got, tc.want)
		}
	}
}
