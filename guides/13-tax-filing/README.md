# 13 · Tax filing

Charge the right tax per region from **your own table**, see what you collected,
and get a function call when it is time to file.

```text
/ ──POST /buy──▶ customer's address → tax rates → Checkout ──▶ /report  (tax to pay per region)
period closes ──▶ your OnFiling function: region, amount, due date, how to file
```

Which tax setup do you need?

| Setup                                | Who works out the tax | Who files |
| ------------------------------------ | --------------------- | --------- |
| **This guide**: `client.Taxes`       | You, from your table  | You, when `OnFiling` calls you |
| **Stripe Tax**: `WithAutomaticTax()` ([guide 10](../10-tax)) | Stripe | You (`OnFiling` works here too), or Stripe's paid filing |
| **Merchant of record**: Lemon Squeezy, or Stripe [Managed Payments](https://docs.stripe.com/payments/managed-payments) | They do | They do, where they cover it |

> This library adds up tax and reminds you. It does not submit returns and is
> not tax advice: check your registrations, rates and deadlines with the tax
> authority or an accountant. Only charge tax where you are registered.

## Run it

```sh
export STRIPE_SECRET_KEY=sk_test_...
go run ./guides/13-tax-filing
```

Open <http://localhost:4242>, buy a lamp for **California** with
`4242 4242 4242 4242`, then click **Pretend the month is over**. The terminal shows:

```text
File Sales Tax for US-CA
Period: 2026-12-01 to 2026-12-31
Due: 2027-01-31
USD: taxable sales 40.00, tax collected 2.90, tax refunded 0.00, to pay 2.90
How to file: Sign in to your state tax portal and file a sales and use tax return.
```

At startup you also see last month's filing: it closed and was never notified.

## The code, step by step

**1. List your regions**

```go
table, err := stripe.NewTaxTable(
    stripe.TaxRegion{
        Country: "US", State: "CA", Name: "Sales Tax", Percentage: 7.25, TaxType: "sales_tax",
        Filing: stripe.FileQuarterly, DueDay: 31, // 31 = last day of the month after the period
        HowToFile: "https://...  account 123-456",
    },
    stripe.TaxRegion{Country: "DE", Name: "VAT", Percentage: 19, Inclusive: true, TaxType: "vat", Filing: stripe.FileMonthly, DueDay: 10},

    // A state row adds to the country row (GST + PST)...
    stripe.TaxRegion{Country: "CA", Name: "GST", Percentage: 5, Filing: stripe.FileQuarterly},
    stripe.TaxRegion{Country: "CA", State: "BC", Name: "PST", Percentage: 7, Filing: stripe.FileQuarterly},
    // ...unless it replaces it (HST).
    stripe.TaxRegion{Country: "CA", State: "ON", Name: "HST", Percentage: 13, ReplacesCountry: true, Filing: stripe.FileQuarterly},
)
taxes := client.Taxes(table)
```

The library ships no rates: they change, and they depend on your registration
and on what you sell. Rows go down to the state. If you need US city and county
rates, use Stripe Tax to charge and keep the table for filing.

**2. Give the customer an address**

```go
client.CreateCustomer(ctx, stripe.CreateCustomerParams{
    Email:   "a@example.com",
    Address: stripe.Address{Country: "US", State: "CA"},
    // TaxExempt: stripe.TaxReverseCharge, // e.g. a business with a valid VAT id
})
```

A shipping address on the customer wins over the billing address. If the address
is too vague (no country, or `"California"` instead of `"CA"`) you get
`stripe.ErrTaxLocation` rather than a silent 0%. The tax is fixed when you create
the Checkout session: a different address typed there does not change it.

**3. Show the tax, then charge it**

```go
calc, err := taxes.Calculate(ctx, cus.ID, stripe.Dollars(40)) // calc.Subtotal, calc.Tax, calc.Total

rates, err := taxes.RatesFor(ctx, cus.ID) // creates the Stripe tax rates on first use
cart.WithTaxRates(rates...)

// Subscriptions
client.CheckoutSubscription(ctx, stripe.SubscriptionCheckoutParams{PriceID: id, Customer: cus.ID, TaxRateIDs: rates, ...})
client.Subscribe(ctx, stripe.SubscribeParams{PriceID: id, Customer: cus.ID, TaxRateIDs: rates})
```

No customer yet? Use `table.Calculate(address, amount)` and `taxes.RatesForAddress(ctx, address)`.

**4. Get told when to file**

```go
taxes.OnFiling(func(ctx context.Context, f stripe.TaxFiling) error {
    // f.Region, f.PeriodStart, f.DueDate, f.Totals, f.Owed("usd")
    return email(ctx, "Tax due in "+f.Region.Code(), f.Guide())
})
go taxes.Run(ctx) // or call taxes.NotifyDue(ctx, time.Now()) from a daily cron job
```

- Called once per region and period, also when nothing was sold: many
  authorities want a return for zero.
- Return an error and it is called again on the next check.
- Set `Since` on a region to the date you registered, and periods missed while
  your app was down are notified too.

**5. Remember filings across restarts**

By default this is kept in memory, so a restart notifies the last period again.
In production, implement two methods on a table with a unique `filing_id`:

```go
func (s *store) IsNotified(ctx context.Context, id string) (bool, error)
func (s *store) MarkNotified(ctx context.Context, id string) error

taxes := client.Taxes(table, stripe.WithTaxFilingStore(store))
```

**6. Look at any period**

```go
report, err := taxes.Report(ctx, from, to)
```

## What is counted

The amounts are read from Stripe's own records, so there is no ledger to keep.

| Counted                                                    | Not counted                                    |
| ---------------------------------------------------------- | ---------------------------------------------- |
| Paid Checkout sessions and invoices, on the day they were paid | Payments you charge directly (`ChargeCustomer`) |
| Manual tax rates and Stripe Tax                            | Invoices paid more than 90 days after creation |
| Refunds and credit notes, on the day they were made        | Lost disputes                                  |

- A partial refund gives back tax in proportion, unless a credit note says how
  much of it was tax.
- Currencies are kept apart. Convert them the way your tax authority asks.
- Periods use UTC. Change it with `stripe.WithTaxTimeZone(loc)`.
- Tax collected for a region that is missing from the table is logged as a
  warning and has `Listed: false` in the report.
- Stripe files the tax of Managed Payments sales. One-off sales are left out, but
  subscription invoices are not: subtract them yourself if you use both.
- Marketplaces: `client.ForAccount("acct_...").Taxes(table)` handles a seller's taxes.

## Test it

| Try                                  | Result                                             |
| ------------------------------------ | -------------------------------------------------- |
| Buy for California                   | $40.00 + $2.90                                     |
| Buy for Germany                      | $40.00, of which $6.39 VAT                         |
| Buy for Texas                        | $40.00, no tax: not in the table                   |
| Refund a payment in the Dashboard    | `/report` goes down                                |
| Pretend the month is over, twice     | Notified the first time only                       |

## Next

→ Back to the [guides index](../README.md)
