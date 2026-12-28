// Guide 13: charge tax by region from your own table, and get told what to file. See README.md.
package main

import (
	"context"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"os"
	"time"

	"ella.to/stripe"
)

const addr = "localhost:4242"

func main() {
	client := stripe.New(mustEnv("STRIPE_SECRET_KEY"))

	// 1. Where you are registered, what you charge there and how you file.
	// Example values: use your own registrations, rates and deadlines.
	table, err := stripe.NewTaxTable(
		stripe.TaxRegion{
			Country: "US", State: "CA", Name: "Sales Tax", Percentage: 7.25, TaxType: "sales_tax",
			Filing: stripe.FileMonthly, DueDay: 31,
			HowToFile: "Sign in to your state tax portal and file a sales and use tax return.",
		},
		stripe.TaxRegion{
			Country: "DE", Name: "VAT", Percentage: 19, Inclusive: true, TaxType: "vat",
			Filing: stripe.FileMonthly, DueDay: 10,
			HowToFile: "Submit the VAT return in the tax office's online portal.",
		},
	)
	if err != nil {
		fatal("tax table", "err", err)
	}
	taxes := client.Taxes(table)

	// 2. Called once per region when a filing period closes.
	taxes.OnFiling(func(ctx context.Context, f stripe.TaxFiling) error {
		slog.Info("time to file", "id", f.ID, "owed_usd_cents", f.Owed("usd"), "due", f.DueDate.Format(time.DateOnly))
		fmt.Println("\n" + f.Guide()) // send this by email, chat, ...
		return nil
	})
	go taxes.Run(context.Background())

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<h1>Desk Lamp — $40.00</h1><form method="POST" action="/buy">Ship to
<select name="to"><option value="US-CA">California</option><option value="US-TX">Texas</option><option value="DE-">Germany</option></select>
<button>Buy</button></form>
<p><a href="/report">Tax this month</a></p>
<form method="POST" action="/close-month"><button>Pretend the month is over</button></form>`)
	})

	// 3. The customer's address decides the tax.
	mux.HandleFunc("POST /buy", func(w http.ResponseWriter, r *http.Request) {
		to := r.FormValue("to")
		if len(to) < 3 {
			http.Error(w, "unknown destination", http.StatusBadRequest)
			return
		}
		cus, err := client.CreateCustomer(r.Context(), stripe.CreateCustomerParams{
			Email:   "buyer@example.com",
			Address: stripe.Address{Country: to[:2], State: to[3:]},
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		price := stripe.Dollars(40)
		calc, err := taxes.Calculate(r.Context(), cus.ID, price) // to show the price
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		slog.Info("calculated", "to", to, "subtotal", calc.Subtotal, "tax", calc.Tax, "total", calc.Total)

		rates, err := taxes.RatesFor(r.Context(), cus.ID) // to charge it
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		session, err := client.Checkout(r.Context(), stripe.CheckoutParams{
			Cart:       stripe.NewCart("usd").AddItem("Desk Lamp", price, 1).WithTaxRates(rates...),
			Customer:   cus.ID,
			SuccessURL: "http://" + addr + "/report",
			CancelURL:  "http://" + addr + "/",
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		http.Redirect(w, r, session.URL, http.StatusSeeOther)
	})

	// 4. What has been collected so far, straight from Stripe.
	mux.HandleFunc("GET /report", func(w http.ResponseWriter, r *http.Request) {
		start, end := thisMonth()
		report, err := taxes.Report(r.Context(), start, end)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		fmt.Fprint(w, `<h1>Tax this month</h1><ul>`)
		for _, s := range report {
			fmt.Fprintf(w, "<li>%s %s", html.EscapeString(s.Region.Code()), html.EscapeString(s.Region.Name))
			for _, t := range s.Totals {
				fmt.Fprintf(w, " — %.2f %s to pay on %.2f of sales", float64(t.Owed())/100, t.Currency, float64(t.Taxable)/100)
			}
			fmt.Fprint(w, "</li>")
		}
		fmt.Fprint(w, `</ul><a href="/">Back</a>`)
	})

	// 5. Run does this by itself when the month really ends.
	mux.HandleFunc("POST /close-month", func(w http.ResponseWriter, r *http.Request) {
		_, end := thisMonth()
		if err := taxes.NotifyDue(r.Context(), end); err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		fmt.Fprint(w, `<h1>Done</h1><p>See the terminal. Each filing is only notified once.</p><a href="/">Back</a>`)
	})

	slog.Info("listening", "url", "http://"+addr)
	if err := http.ListenAndServe(addr, mux); err != nil {
		fatal("server stopped", "err", err)
	}
}

func thisMonth() (start, end time.Time) {
	now := time.Now().UTC()
	start = time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	return start, start.AddDate(0, 1, 0)
}

func mustEnv(name string) string {
	v := os.Getenv(name)
	if v == "" {
		fatal("missing environment variable", "name", name)
	}
	return v
}

func fatal(msg string, args ...any) {
	slog.Error(msg, args...)
	os.Exit(1)
}
