package model

import "time"

// Email is a saved message still to be sent to a customer, at the address they have when it is sent.
type Email struct {
	ID         int64
	CustomerID int64
	Subject    string
	Body       string
	CreatedAt  time.Time
}
