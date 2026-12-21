package dto

import "clientportal/internal/model"

// VisitResponse is one job from RecurringJob_Go as returned by the API.
type VisitResponse struct {
	JobID     string `json:"job_id"`
	Service   string `json:"service"`
	Date      string `json:"date"`
	Time      string `json:"time"`
	Minutes   int    `json:"minutes"`
	Status    string `json:"status"`
	Recurring bool   `json:"recurring"`
}

// FromVisit maps a domain visit to its response.
func FromVisit(v model.Visit) VisitResponse {
	return VisitResponse{JobID: v.JobID, Service: v.Service, Date: v.Date, Time: v.Time, Minutes: v.Minutes, Status: v.Status, Recurring: v.Recurring}
}
