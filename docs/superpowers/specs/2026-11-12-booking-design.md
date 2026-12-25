# Client Portal backend, slice 2: online booking

Date: 2026-11-12. Status: implemented; updated 2026-12-01 for service templates, recurring series,
work-order storage and payment methods.
Builds on slice 1: `docs/superpowers/specs/2026-11-11-billing-documents-design.md`.

## Purpose

A customer books a visit in three steps: pick a service, pick a day (seven at a time from
tomorrow, paged with Before and After), pick a time (15-minute slots). Admins define the
services. Confirming a booking creates an open estimate, so the slice 1 flow takes over from
there: accept, convert to invoice, pay. A customer can also book a recurring series of a repeating
service; its jobs are placed one at a time as they fall due (see Recurring series).

## Decisions

- Confirming a booking creates an **open** estimate for the service.
- **One visit at a time:** a slot is offered only if it overlaps no other live booking,
  counting the service's duration.
- **Opening hours come from config:** the same every day, in one company timezone.
- A service is a **template**: name, duration, price (the sum of its line items when it has any),
  color, a status (`active`, `archived`, `deleted`), a repeat rule and `set_confirmed`. Admins manage it.
- A customer may hold at most `BOOKING_MAX_LIVE` upcoming live single bookings and at most as many running series. The limit is exact under parallel requests: booking locks the customer row first.
- Clients send and receive **business-local** dates and times (`"2026-11-12"`, `"07:00"`); the
  server does all timezone conversion.
- Admin endpoints need the `X-Admin-Key` header (one shared static key). It and the
  unauthenticated `X-Customer-ID` header are known shortcuts to replace with real auth before
  going public.

## 1. Data model

### `services` (migration 000006, extended by 000013)

| Column | Type | Notes |
|---|---|---|
| `id` | `BIGINT` identity, PK | |
| `name` | `TEXT NOT NULL` | |
| `duration_minutes` | `INT NOT NULL` | CHECK between 15 and 480 and a multiple of 15 |
| `price_cents` | `BIGINT NOT NULL` | CHECK >= 0 |
| `created_at`, `updated_at` | `TIMESTAMPTZ NOT NULL` | default `now()` |
| `color` | `TEXT` | `#RRGGBB` or null (000013) |
| `status` | `TEXT NOT NULL` | `active` (default), `archived`, `deleted` |
| `repeat_unit`, `repeat_every`, `repeat_by` | `TEXT`, `INT`, `TEXT` | repeat rule: unit `off` (default), `daily`, `weekly`, `monthly`, `yearly`; every >= 1; `by` (`weekday` or `monthday`) only for monthly |
| `ends_kind`, `ends_after`, `ends_on` | `TEXT`, `INT`, `DATE` | `never` (default), `after` N jobs, or `on_date` |
| `set_confirmed` | `BOOLEAN NOT NULL` | default true |

`service_items` (000013): `service_id` FK (cascade), `position`, `name`, `description`, `quantity` > 0,
`unit_price_cents` >= 0. The template's items are copied onto each job's estimate.

### `booking_series` (000013, 000016)

One customer's recurring booking of a template: `customer_id`, `location_id`, `service_id`,
`first_starts_at`, `generated_through DATE NOT NULL` (the last date already placed or skipped),
`ended_at TIMESTAMPTZ` (set when the series ends). Partial index on `generated_through` for running series.

### `bookings` (migration 000007)

| Column | Type | Notes |
|---|---|---|
| `id` | `BIGINT` identity, PK | |
| `customer_id` | `BIGINT NOT NULL` FK → `customers` | indexed |
| `location_id` | `BIGINT NOT NULL` FK → `locations` | indexed |
| `service_id` | `BIGINT NOT NULL` FK → `services` | indexed; deleting a service with bookings is 409 |
| `estimate_id` | `BIGINT NOT NULL` FK → `billing_documents`, unique | the estimate this booking created |
| `starts_at`, `ends_at` | `TIMESTAMPTZ NOT NULL` | CHECK `ends_at > starts_at`; the end is fixed at booking time, so editing a service never moves existing visits |
| `cancelled_at` | `TIMESTAMPTZ` | set when cancelled; frees the slot |
| `series_id` | `BIGINT` FK → `booking_series` | null for a single booking; indexed (000013) |
| `created_at`, `updated_at` | `TIMESTAMPTZ NOT NULL` | default `now()` |

Migration 000015 moved the work-order state (`status`, `started_at`, `completed_at`, `notes`) off
`bookings` into `work_orders`; see Work orders.

Constraint `bookings_no_overlap` (since migration 000029 it leaves out visits staff moved):
`EXCLUDE USING gist (tstzrange(starts_at, ends_at) WITH &&) WHERE (cancelled_at IS NULL)`.
The ranges are half-open, so touching visits (09:00–09:30 and 09:30–10:00) are allowed. Two
concurrent overlapping bookings: the database accepts exactly one. No extension is needed.

## 2. Booking rules

Config (all optional, with defaults):

| Variable | Default | Meaning |
|---|---|---|
| `BUSINESS_TZ` | `America/Chicago` | the company timezone (a guess from the Texas sample data) |
| `BOOKING_OPEN` | `07:00` | first start time of the day |
| `BOOKING_CLOSE` | `17:00` | every visit must end by this time |
| `BOOKING_STEP_MINUTES` | `15` | slot grid |
| `BOOKING_HORIZON_DAYS` | `90` | the last bookable date is today + this many days |
| `BOOKING_MAX_LIVE` | `3` | upcoming live single bookings, and running series, one customer may hold |
| `JOB_LEAD_HOURS` | `24` | how long before its start a series job is placed |

- **Bookable dates:** from tomorrow through today + horizon, with "today" taken in
  `BUSINESS_TZ`.
- **Slots** for a service on a bookable date are the local times `open, open+step, …` where
  `start + duration <= close`, and `[start, start+duration)` overlaps no live booking. Local
  times stay local on a daylight-saving changeover day.
- **Confirming** (one transaction):
  1. Validate the date and time: a real date and an `HH:MM` time, on the grid, the whole visit
     inside opening hours, the date bookable.
  2. Check that the service exists and that the location belongs to the customer.
  3. Create an **open** estimate for that location, dated the visit day, with one line: the
     service name, quantity 1, the service price.
  4. Insert the booking. An overlap fails `bookings_no_overlap`; the transaction rolls back and
     the answer is 409.
- **Cancelling:** declining the estimate (`POST /estimates/:id/decline`) sets the booking's
  `cancelled_at` in the same transaction. Accepting or converting leaves the booking alone.
  `POST /bookings/:id/cancel` cancels the booking and declines its estimate while the estimate
  is open or accepted and not yet converted. There is no rescheduling (cancel and book again).

### Recurring series

- `POST /booking-series` (same body as `POST /bookings`) records a series of a service that repeats
  and returns 201 `{"id": 5}`. It creates no job. 400 if the service does not repeat or its rule ends
  before the chosen date; 409 if the customer already has a running series of that service.
- A ticker (`BookingService.GenerateDue`) places each job as it comes within `JOB_LEAD_HOURS`: an
  estimate, a booking and its work order, the same as a single booking, then moves
  `generated_through`. A date whose slot is taken, or already past, is skipped and logged; for a taken slot the customer is also emailed (when they have an address), once per run. The email is saved in `email_outbox` (migration 000027) with the skip and retried by the job run for 3 days.
- A series ends on `DELETE /booking-series/:id` (204), when its template is deleted (within a
  minute, and RecurringJob is told), or when its rule runs out. Jobs already placed stay; cancel them one by one.

## 3. API

All routes under `/api/v1`, with slice 1's conventions for JSON, error bodies, `{"data": [...]}`
lists and status codes.

### Services (no `X-Customer-ID`)

| Method and path | Does |
|---|---|
| `GET /services` | all services, by name; not paginated |
| `GET /services/:id` | one service |
| `POST /services` | admin: create |
| `PUT /services/:id` | admin: replace name, duration, price |
| `GET /admin/services` | admin: all services, archived and deleted included |
| `POST /services/:id/archive`, `POST /services/:id/restore` | admin: change the status |
| `DELETE /services/:id` | admin: delete; 409 if bookings use it |

Body: `{"name": "Bi-Monthly Service", "duration_minutes": 30, "price_cents": 6500}`, plus optional
`color`, `set_confirmed`, `items` (up to 100; when given, `price_cents` is ignored) and
`repeat` (`unit`, `every`, `by`, `ends`, `ends_after`, `ends_on`). The name is
required (trimmed, at most 200 characters); the duration is a multiple of 15 between 15 and 480;
the price is from 0 to 10,000,000,000. Response: the same fields plus `id`.

### Day and time (`X-Customer-ID` required)

| Method and path | Does |
|---|---|
| `GET /booking/days?from=YYYY-MM-DD` | up to seven bookable dates starting at `from` (default: tomorrow), clipped to the bookable range |
| `GET /services/:id/slots?date=YYYY-MM-DD` | free start times for that service on that date |

```json
{"days": [{"date": "2026-11-13", "weekday": "Friday"}], "previous": "2026-11-06", "next": "2026-11-20"}
{"date": "2026-11-13", "slots": ["07:00", "07:15"]}
```

- `previous` is `from - 7 days`, clipped to tomorrow, and absent when `from` is tomorrow.
- `next` is `from + 7 days`, absent when that is past the horizon.
- A `from` or `date` outside the bookable range is 400. A full day gives `"slots": []`.

### Bookings (`X-Customer-ID` required)

| Method and path | Does |
|---|---|
| `POST /bookings` | confirm; 201 with the booking |
| `GET /bookings` | the customer's live bookings that have not ended, soonest first; not paginated |
| `GET /bookings/:id` | one of the customer's bookings, cancelled or not |
| `POST /bookings/:id/cancel` | cancel a live booking and decline its estimate; 409 once it became an invoice |
| `POST /booking-series`, `DELETE /booking-series/:id` | start or end a recurring series (see above) |

Request: `{"service_id": 1, "location_id": 3, "date": "2026-11-13", "time": "07:00"}`.

Response:

```json
{
  "id": 8,
  "service": {"id": 1, "name": "Bi-Monthly Service", "duration_minutes": 30, "price_cents": 6500},
  "location": {"id": 3, "street": "West Loop 1604 South", "city": "San Antonio", "state": "TX", "postal_code": "12341"},
  "date": "2026-11-13", "time": "07:00",
  "starts_at": "2026-11-13T07:00:00-06:00", "ends_at": "2026-11-13T07:30:00-06:00",
  "cancelled": false,
  "estimate": {"id": 41, "number": 5004, "status": "open", "total_cents": 6500}
}
```

The `service` object shows the service as it is now; `starts_at` and `ends_at` show what was
booked.

| Code | When |
|---|---|
| 400 | bad date or time format; off the grid; outside opening hours or past closing; a date outside the bookable range |
| 404 | the service is missing; the location is missing or another customer's; the booking is another customer's |
| 409 | the slot was taken meanwhile; the customer is at `BOOKING_MAX_LIVE` bookings or series; work on the booking has started |

Existing endpoint change: `POST /estimates/:id/decline` also cancels the linked booking.

## 4. Code layout

```
migrations/000006_create_services.{up,down}.sql
migrations/000007_create_bookings.{up,down}.sql
internal/config/config.go             + the five BOOKING/BUSINESS settings, as model.Hours
internal/model/service.go             Service
internal/model/booking.go             Booking, Hours, Interval; pure rules: BookableRange,
                                      Days, ParseSlot, FreeSlots
internal/repository/service.go        Services: CRUD
internal/repository/booking.go        booking SQL as methods on BillingDocuments (shares its WithTx)
internal/repository/errors.go         + 23P01 (exclusion violation) → ErrConflict
internal/service/catalog.go           Catalog: service CRUD
internal/service/booking.go           BookingService: Days, Slots, Book, List, Get
internal/service/billing_document.go  Transition: declining an estimate cancels its booking
internal/dto/service.go, internal/dto/booking.go
internal/handler/service.go, internal/handler/booking.go, router.go
migrations/000013..000017             templates and items, work orders, lazy series jobs, payment method
cmd/api/main.go                       the ticker that calls GenerateDue
internal/app/app.go                   app.New(pool, cfg, log)
```

- Bookings are written in the same transaction as their estimate, so their SQL is on the
  existing `BillingDocuments` repository, reached through its `WithTx`.
- The slot arithmetic is pure functions with no clock or database, so every case is a
  table test.
- The service-layer type for admin services is `service.Catalog`, to avoid
  `service.ServiceService`.
- The clock is injected as `now func() time.Time`.

## 5. Tests

- **Unit, model:** the bookable range around midnight in the business timezone; day paging and
  its clipping; date and time parsing (formats, grid, hours, past closing); free slots (empty
  day, a 45-minute booking blocking three starts, a booking blocking a start only through
  overlap, touching visits, the last slot that fits); a daylight-saving changeover day.
- **Unit, service:** Book with mocked repositories (unknown service or location is 404; the
  estimate is open with the service name and price; a conflict passes through); declining an
  estimate cancels its booking.
- **Unit, handler:** binding and validation failures for services and bookings.
- **Integration:**
  - the exclusion constraint;
  - service CRUD and delete blocked by a booking;
  - the full path (service, days, slots, book, estimate open, accept, convert, pay);
  - booked and overlapping slots disappear;
  - concurrent booking of one slot: one 201, one 409;
  - decline frees the slot;
  - 400 cases;
  - another customer's location is 404;
  - day paging edges.
- **Series and work orders:** `tests/unit/service/series_test.go`, `work_order_test.go`,
  `tests/integration/bookings/series_test.go`, `tests/integration/migrations/integrity_test.go`.
- Done means `task test`, `task test:integration` and `task check` pass.

## Work orders

Every booking has one work order, a row in `work_orders` (migration 000015) linked to the booking
and to the service template, and created in the same statement as the booking. It copies
`customer_id` and `service_id` from the booking so a customer's list needs no join. The status moves `scheduled` → `in_progress` → `completed`,
and a cancelled booking reports `cancelled`. Staff move it with the admin key and no customer
header; customers read it as `work_order` in the booking responses.

| Method and path | Does |
|---|---|
| `POST /bookings/:id/start` | admin: scheduled → in progress; 204 |
| `POST /bookings/:id/complete` | admin: in progress → completed, optional `{"notes": "..."}` (send `{}` for none); 204 |

404 for a missing booking; 409 when the booking is cancelled or not in the status the step needs.

Completing the job of a recurring series also bills it: the estimate is accepted and turned into a
draft invoice, unless the customer already converted or declined it.

`GET /work-orders?status=&service_id=&limit=&cursor=` (customer) lists the customer's own work
orders, newest first, past and cancelled ones included. Each item is the booking response with
its `work_order` (`id`, `status`, times, `notes`). `status` is one of `scheduled`, `in_progress`,
`completed`, `cancelled`; `next_cursor` continues the list, as in `GET /customers`.

## Payment methods

Migration 000017 adds `payments.method` (`cash`, `check`, `card`, `other`; default `other`) and, for
cards, `card_brand` and `card_last4`, for reports. `POST /invoices/:id/payments` accepts
`cash`, `check` or `other`; a card payment goes through `POST /invoices/:id/pay`, which knows the card.

The saved-card routes (`/payment-methods`, `/invoices/:id/pay`) are **off unless `STRIPE_API_KEY` is set**:
with the key, `cmd/api` wires `internal/payment.Stripe` (Stripe's REST API, US dollars unless `STRIPE_CURRENCY` says otherwise; webhooks only when `STRIPE_WEBHOOK_SECRET` is set, see below); without it
`cmd/api` passes no `PaymentGateway`. `Charge` returns the PaymentIntent id, which `Refund` needs. When a charge
succeeds but the payment cannot be booked, `PayInvoice` refunds the charge (`PaymentGateway.Refund`); a failed
refund is returned with the charge key and logged, for staff to settle by hand.

**Cards that need the bank (3-D Secure).** An off-session charge the bank wants the cardholder to confirm is not a
plain failure: `POST /invoices/:id/pay` answers **402** with `error.code` `action_required`, plus
`error.payment_intent_id` and `error.client_secret`. Nothing is booked. The browser confirms the intent with that
secret (Stripe.js), then calls `POST /invoices/:id/pay/confirm` with `{"payment_intent_id": ...}` (no
`Idempotency-Key`: the intent id is the key, so confirming twice, even at once, books once). The service reads the intent from Stripe and books the payment only if it succeeded, is the
customer's own, was made for this invoice (`metadata[invoice_id]`, set by `Charge`), has not been refunded, and still
matches the balance due; an intent that no longer fits the invoice is refunded, like a booking that fails. Without the
webhook below, a customer who confirms with the bank but never calls confirm is charged and the invoice stays open until
the confirm call is made.

**Stripe webhook.** That gap is closed when `STRIPE_WEBHOOK_SECRET` (`whsec_...`, needs `STRIPE_API_KEY`) is set:
`POST /webhooks/stripe` then exists, outside `/api/v1` and its keys and sessions. Its only protection is the
`Stripe-Signature` header (HMAC-SHA256 of `timestamp.body`, within 5 minutes, any one of several `v1` values;
`payment.VerifySignature`), checked before the body is read as anything else; a bad one is a 400. Only
`payment_intent.succeeded` for an intent with our `metadata[invoice_id]` does anything: it finds the customer by their
Stripe customer id and runs the same `ConfirmPayment`, which re-reads the intent from Stripe, so the event body is only
a hint. The booking key comes from the intent, so the webhook, Stripe's retries and the customer's own confirm book
once between them. Other events, intents that are not ours, and outcomes a retry cannot change (not found, conflict,
payment failed) are answered 200 and logged; any other failure is a 5xx, so Stripe retries. Point the endpoint at
`<host>/webhooks/stripe` and subscribe it to `payment_intent.succeeded`, `payment_intent.payment_failed` and
`charge.refunded`.

**Currency and cards.** Charges are in `STRIPE_CURRENCY` (a three-letter code, default `usd`; it needs `STRIPE_API_KEY`).
Amounts are whole cents, so `config.Load` refuses zero- and three-decimal currencies (jpy, kwd and the like): Stripe
would read the same integer as a different sum. ReportsGO and DashboardGO show amounts with no currency symbol, so they
do not change with it. `Stripe.ListCards` pages through the customer's cards 100 at a time, up to 1,000.

**Failed and refunded payments.** Migration 000021 gives `payments` a `status` (`paid`, `failed`, `refunded`) and a
`gateway_ref` (the PaymentIntent id, stored with every card payment from then on). Only paid payments count toward an
invoice. The same webhook handles two more events, each for one of our invoices:

- `payment_intent.payment_failed` keeps a failed attempt as a `failed` payment (amount, card summary best effort, one
  row per charge) and does not touch the invoice. A failure with code `authentication_required` is skipped: that card
  can still succeed through the 3-D Secure flow above. A decline is still answered 402 to the pay call itself, so a
  failure is only *recorded* when the webhook is on.
- `charge.refunded` finds the payment by the charge's PaymentIntent. When the refund covers the payment, it becomes
  `refunded`, its amount comes off `amount_paid_cents` and the invoice goes back to `open` (nothing paid) or
  `partially_paid`, under the invoice row lock; repeating it changes nothing. A partial refund, a payment we do not
  have (including the portal's own refund of a charge it could not book) and payments from before `gateway_ref` are
  logged and left for staff. Disputes (`charge.dispute.created`) are logged only.

The reporting views carry the status (`reports.payments.status`; ReportsGO's `reports_live.payments`), so the Payments
report shows `failed` and `refunded` rows and the collected totals leave them out. When a refund leaves the invoice with
nothing paid (`open`), the visit's RecurringJob invoice goes from `paid` to `refunded`, which also frees the visit for a
new invoice (`Client.InvoiceRefunded`, best effort like every mirror step). An invoice that stays `partially_paid`
keeps its RecurringJob invoice `paid`, because RecurringJob never mirrored part payments. The reopened portal invoice
paid again finds no sent RecurringJob invoice, so `InvoicePaid` only logs a warning until staff send a new one.

## RecurringJob sync

The portal can mirror its bookings into one RecurringJob_Go tenant schema. It is **off unless
`RECURRINGJOB_DATABASE_URL` is set**; `RECURRINGJOB_SCHEMA` (a lowercase schema name) is then required, and
`config.Load` rejects a missing or malformed one, and a schema set without the URL. With it, `cmd/api` dials a pool
pinned to that schema, and only that schema: there is no `public` fallback, so a wrong schema fails instead of
touching the portal's own tables of the same name (`recurringjob.Dial`). `cmd/api` passes `recurringjob.Client` to
the services as `RecurringJobSync` and `VisitLister`; without the URL both are nil and every step is skipped.

- **Direct table writes, idempotent steps.** The two databases share no transaction, so each call is its own step.
  Migration 000020 adds `recurringjob_links` (`kind`, `local_id`, `remote_id` uuid) to map a portal customer,
  location, service, booking or series to its RecurringJob row; `ensure` saves the link with a new id first, then
  inserts the row under that id unless it exists, so a repeated step never makes a second row.
- **What is mirrored:** a booking becomes an unconfirmed job (`BookingCreated`); a recurring series becomes one job
  whose recurrence repeats it, and its bookings are that job's visits (`SeriesCreated`, `SeriesEnded`, which also
  cancels the first visit of a series that ends before it); a recurring visit skipped because its time was taken is
  cancelled there too (`VisitSkipped`), but one skipped because its time had passed is not, as staff may have done it; a declined
  or cancelled estimate cancels the visit's occurrence, unpaid invoices and unfinished work orders
  (`EstimateCancelled`); a fully paid portal invoice marks the matching sent RecurringJob invoice paid
  (`InvoicePaid`, retried until staff have sent it).
- **Edits.** The customer, location and service rows are copied at first use. Editing one that has a copy saves a
  `customer_updated`, `location_updated` or `service_updated` step (migration 000024) in the edit's own statement, and
  the timer overwrites the copy's name, email and phone, address, or service name. The portal wins over changes staff
  made there. The portal's length limits match RecurringJob's columns (postal code 20, city and state 100, email 255).
- **A new repeat rule on running series.** RecurringJob works out past visits from the rule too, and an open past visit
  locks the later ones, so the rule of a job that has begun is never replaced. The service edit marks its running series
  (`booking_series.replaced_rule`, migration 000025) and `GenerateDue` splits each one: the placed visits and their job
  move to an ended series with the old rule, and the series keeps its id and goes on from its next visit with a new job.
  Placed visits count toward "ends after N" (`prior_visits`). A series with nothing placed yet gets the new rule on
  its job (`series_rule_changed`); an edit of only the length or end changes just those there (`series_updated`). An edit is a 409 when a running series cannot follow it: the
  service stops repeating, or RecurringJob cannot repeat it exactly.
- **Outbox.** Each step is saved in `recurringjob_outbox` (migration 000023) in the portal change's own transaction and
  runs right after the commit; a failure never fails the portal action. `RetrySyncs`, on a one-minute timer, retries
  what is left after 1, 2, 4 ... then every 60 minutes, and never gives up. Claiming a step books its next try first, so
  a crash only delays it. A real failure older than a day is logged as an error; waiting for staff stays a warning.
- **Order.** Steps of one stream run in order: booking (create, cancel), series (create, skip, end), invoice (paid,
  refunded). A step also waits until its booking's or series' job is created. A payment that waits for staff holds up
  neither a cancel nor the end of a series. A refund makes a waiting payment drop out, and paying again makes a
  waiting refund drop out: each step reads the portal invoice's current status.
- **Visits staff move.** Rescheduling a visit in RecurringJob marks its day `rescheduled` and opens the new day. Cancel,
  paid and refunded steps follow it there (`VisitSkipped` does not: the new day does not have the taken time). On the
  same one-minute timer `FollowMoves` stores the new start in `bookings.moved_starts_at` (migration 000028) and saves an
  email to the customer. `starts_at` stays as booked, since it matches the visit to RecurringJob. Bookings show the new
  day, with the booked date in `moved_from`; the upcoming list, the booking limit, the cancel check and
  the free times use the new day. `bookings_no_overlap` leaves moved visits out (migration 000029), and a booking is
  refused at the time a moved one holds. A recurring visit whose time is taken when it is placed, but which staff had
  already moved, is booked on its new day (`MovedDay`). Limits: a move is known up to a minute later, and staff can move
  a visit onto a taken time, which is logged.
- **`GET /visits`** (customer session; route exists only when connected) lists the customer's jobs from
  RecurringJob, newest first, in the usual `{"data": [...]}` envelope but with no `next_cursor`. shortcut: the
  newest 100 jobs, and a recurring job shows only its first date; expand occurrences and add a cursor when the
  portal needs a calendar.
- **Jobs staff make in RecurringJob hold their times** when `RECURRINGJOB_API_URL` is set. Free times, booking and
  placing a series' visits ask its `GET /visits` (`StaffVisits`) and leave out the portal's own jobs. It is asked over
  HTTP so the repeat rules are not copied here. When it cannot answer, the portal logs a warning and goes by its own
  bookings. The portal sends its own `visits` key (`RECURRINGJOB_API_KEY`), which opens nothing else there. Limit: staff can still make a job on a time the
  portal booked, or at the same moment as a booking.
- **Series it cannot repeat exactly are refused when booked** (`RecurringJobSync.CheckSeries`, a 400): a monthly
  series on day 29-31 and a yearly one on 29 February, which RecurringJob clamps and the portal skips.
- **Known limits:**
  - A clash is found only when the visit is placed (`JOB_LEAD_HOURS` ahead); until then RecurringJob shows both jobs.
  - A payment that waited is marked paid up to an hour after staff send the RecurringJob invoice.
  - A visit already booked shows a series' new length in RecurringJob, while the portal keeps the old one.
  - Ending a series ends its RecurringJob rule on the day of the last live booking the portal already placed, not
    on today.

## Out of scope

Rescheduling; several crews; per-weekday hours and holidays; admin authentication; technicians,
travel time, reminders; work-order assignment, photos and checklists.

## Reports

ReportsGO reads this database through the `reports` schema (migrations 000018 and 000019), as the read-only role
`reports_ro`. The views are plain, not materialized.

| View | Holds |
|---|---|
| `customers` | id, account number, name, created_at, `location_count`, **email and phone** (readable by anyone with the role) |
| `locations` | id, customer_id, address, created_at |
| `services` | template fields: name, duration, price, status, repeat rule |
| `booking_series` | a customer's recurring booking; `status` is `active` or `ended` |
| `billing_documents` | invoices and estimates, with `balance_due_cents` |
| `payments` | amount, method, card brand and last4, invoice number |
| `work_orders` | status is `cancelled` when the booking was cancelled; service name, series and estimate ids |

`payments (paid_at)` and `bookings (starts_at)` are indexed for date-range reports. The role is created once per
database by an operator, with a password that never enters git:
`psql "$DATABASE_URL" -v pw='...' -f seeds/reports_role.sql`. It can read `reports` and nothing in `public`; views added
later are readable without rerunning the script.
