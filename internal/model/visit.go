package model

// Visit is a customer's job as RecurringJob_Go reports it.
type Visit struct {
	JobID     string
	Service   string
	Date      string // YYYY-MM-DD, business-local
	Time      string // HH:MM, business-local
	Minutes   int
	Status    string
	Recurring bool
}
