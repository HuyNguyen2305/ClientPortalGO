package recurringjob

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"clientportal/internal/model"
)

// WithAPI lets StaffVisits read from RecurringJob_Go's HTTP API at base, for the tenant schema, with key, and
// returns the client. The key travels with each request: base must be HTTPS or on a private network.
func (c *Client) WithAPI(base, schema, key string) *Client {
	c.api, c.schema, c.apiKey = base, schema, key
	return c
}

// StaffVisits returns the times that jobs the portal did not make hold on the days from..to (calendar dates). It asks
// RecurringJob over HTTP, not SQL, so the repeat rules live in one place. Without an API it returns none.
func (c *Client) StaffVisits(ctx context.Context, from, to time.Time) ([]model.Interval, error) {
	if c.api == "" {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	q := url.Values{"from": {from.Format(time.DateOnly)}, "to": {to.Format(time.DateOnly)}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.api+"/visits?"+q.Encode(), nil)
	if err != nil {
		return nil, fmt.Errorf("staff visits: %w", err)
	}
	req.Header.Set("X-Tenant-Schema", c.schema) // refused when the key is another business's
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("staff visits: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("staff visits: RecurringJob answered %s", res.Status)
	}
	var body struct {
		Success bool `json:"success"`
		Data    []struct{ JobID, Start, End string }
	}
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
		return nil, fmt.Errorf("staff visits: %w", err)
	}
	if !body.Success {
		return nil, errors.New("staff visits: not an answer from RecurringJob")
	}
	if len(body.Data) == 0 {
		return nil, nil
	}
	const civil = "2006-01-02T15:04:05" // the business's clock, without an offset
	times, jobs := make([]model.Interval, len(body.Data)), make([]string, len(body.Data))
	for i, v := range body.Data {
		start, startErr := time.ParseInLocation(civil, v.Start, c.loc)
		end, endErr := time.ParseInLocation(civil, v.End, c.loc)
		if err := errors.Join(startErr, endErr); err != nil {
			return nil, fmt.Errorf("staff visits: job %s: %w", v.JobID, err)
		}
		if !end.After(start) {
			return nil, fmt.Errorf("staff visits: job %s ends before it starts", v.JobID)
		}
		times[i], jobs[i] = model.Interval{Start: start, End: end}, v.JobID
	}
	// The portal's own jobs are left to its own bookings. Their links are saved before the jobs, so none is missed here.
	rows, err := c.portal.Query(ctx, `SELECT remote_id::text FROM recurringjob_links
		WHERE kind IN ('booking', 'series') AND remote_id = ANY($1::text[]::uuid[])`, jobs)
	if err != nil {
		return nil, fmt.Errorf("staff visits: links: %w", err)
	}
	own, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("staff visits: links: %w", err)
	}
	var busy []model.Interval
	for i, job := range jobs {
		if !slices.Contains(own, job) {
			busy = append(busy, times[i])
		}
	}
	return busy, nil
}
