// Package dto holds the JSON request and response shapes.
package dto

// ErrorBody is the detail of a failed request.
type ErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	// PaymentIntentID and ClientSecret are set only for code action_required: what the browser confirms with the bank.
	PaymentIntentID string `json:"payment_intent_id,omitempty"`
	ClientSecret    string `json:"client_secret,omitempty"`
}

// ErrorResponse is the body of every non-2xx response.
type ErrorResponse struct {
	Error ErrorBody `json:"error"`
}
