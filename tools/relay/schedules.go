package relay

import (
	"context"
	"encoding/json"
	"time"

	webhookrelay "github.com/webhookrelay/webhookrelay-go"

	harness "github.com/webhookrelay/agent-server-harness"
)

type scheduleShape struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Enabled     bool   `json:"enabled"`
	Schedule    string `json:"schedule"`
	Timezone    string `json:"timezone,omitempty"`
	Method      string `json:"method"`
	Destination string `json:"destination"`
	FunctionID  string `json:"function_id,omitempty"`
	Payload     string `json:"payload,omitempty"`
	NextRun     string `json:"next_run,omitempty"`
}

func shapeSchedule(c *webhookrelay.Cron) scheduleShape {
	out := scheduleShape{
		ID: c.ID, Name: c.Name, Enabled: c.Enabled, Schedule: c.Schedule,
		Timezone: c.Timezone, Method: c.Method, Destination: c.Destination,
		FunctionID: c.FunctionID, Payload: clip(c.Payload, 1000),
	}
	if !c.NextRun.IsZero() {
		out.NextRun = c.NextRun.UTC().Format(time.RFC3339)
	}
	return out
}

const cronGuidance = "A five-field cron expression (minute hour day-of-month month " +
	"day-of-week) or a descriptor such as '@daily' or '@every 30m'. Do not put a TZ= " +
	"prefix in it — set the timezone field instead."

func listSchedules(api *webhookrelay.API) harness.Tool {
	return harness.Tool{
		Name: "relay_schedules",
		Purpose: "List recurring webhooks on the account, with their cron expression and " +
			"next run time.",
		Params: harness.NoParams(),
		Needs:  see(harness.DomainSchedules),
		Invoke: func(ctx context.Context, _ json.RawMessage) (harness.Output, error) {
			crons, err := await(ctx, func() ([]*webhookrelay.Cron, error) {
				return api.ListCrons(&webhookrelay.CronListOptions{})
			})
			if err != nil {
				return failed("list schedules", err), nil
			}
			shapes := make([]scheduleShape, 0, len(crons))
			for _, c := range crons {
				shapes = append(shapes, shapeSchedule(c))
			}
			return harness.Data(shapes).As("%d schedules", len(shapes)), nil
		},
	}
}

func createSchedule(api *webhookrelay.API) harness.Tool {
	return harness.Tool{
		Name: "relay_create_schedule",
		Purpose: "Schedule a recurring webhook — Webhook Relay fires the request itself on " +
			"the given schedule. Use it for heartbeats, periodic polls, scheduled " +
			"reports and timer-driven notifications.",
		Params: harness.Object(
			harness.Text("name", "Short name for the schedule.").Required(),
			harness.Text("schedule", cronGuidance).Required(),
			harness.Text("destination", "The URL to call when it fires.").Required(),
			harness.Choice("method", "HTTP method. Defaults to POST.",
				"GET", "POST", "PUT", "PATCH", "DELETE"),
			harness.Text("payload", "Optional request body."),
			harness.Text("timezone", "IANA timezone, e.g. 'UTC' or 'Europe/Vilnius'. Defaults to UTC."),
			harness.Text("function_id", "Optional function that transforms the fired request."),
			harness.Flag("enabled", "Whether it is active. Defaults to true."),
		),
		Needs: change(harness.DomainSchedules),
		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				Name        string `json:"name"`
				Schedule    string `json:"schedule"`
				Destination string `json:"destination"`
				Method      string `json:"method"`
				Payload     string `json:"payload"`
				Timezone    string `json:"timezone"`
				FunctionID  string `json:"function_id"`
				Enabled     *bool  `json:"enabled"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			if a.Name == "" || a.Schedule == "" || a.Destination == "" {
				return harness.Problem("name, schedule and destination are all required"), nil
			}
			cron := &webhookrelay.Cron{
				Name: a.Name, Schedule: a.Schedule, Destination: a.Destination,
				Method: fallback(a.Method, "POST"), Payload: a.Payload,
				Timezone: fallback(a.Timezone, "UTC"), FunctionID: a.FunctionID,
				Enabled: true, Recurring: true,
			}
			if a.Enabled != nil {
				cron.Enabled = *a.Enabled
			}
			created, err := await(ctx, func() (*webhookrelay.Cron, error) {
				return api.CreateCron(cron)
			})
			if err != nil {
				return failed("create schedule "+a.Name, err), nil
			}
			return harness.Data(shapeSchedule(created)).
				As("scheduled %s (%s)", created.Name, created.Schedule), nil
		},
	}
}

func updateSchedule(api *webhookrelay.API) harness.Tool {
	return harness.Tool{
		Name: "relay_update_schedule",
		Purpose: "Change a recurring webhook — its cron expression, destination or payload — " +
			"or pause it by setting enabled to false.",
		Params: harness.Object(
			harness.Text("id", "The schedule ID.").Required(),
			harness.Text("schedule", cronGuidance),
			harness.Text("destination", "Optional new destination URL."),
			harness.Text("method", "Optional new HTTP method."),
			harness.Text("payload", "Optional new request body."),
			harness.Text("timezone", "Optional new IANA timezone."),
			harness.Text("name", "Optional new name."),
			harness.Flag("enabled", "Set false to pause it without deleting it."),
		),
		Needs: change(harness.DomainSchedules),
		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				ID          string  `json:"id"`
				Schedule    *string `json:"schedule"`
				Destination *string `json:"destination"`
				Method      *string `json:"method"`
				Payload     *string `json:"payload"`
				Timezone    *string `json:"timezone"`
				Name        *string `json:"name"`
				Enabled     *bool   `json:"enabled"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			if a.ID == "" {
				return harness.Problem("id is required — call relay_schedules to find it"), nil
			}
			current, err := await(ctx, func() (*webhookrelay.Cron, error) {
				return api.GetCron(a.ID)
			})
			if err != nil {
				return failed("get schedule "+a.ID, err), nil
			}
			if a.Schedule != nil {
				current.Schedule = *a.Schedule
			}
			if a.Destination != nil {
				current.Destination = *a.Destination
			}
			if a.Method != nil {
				current.Method = *a.Method
			}
			if a.Payload != nil {
				current.Payload = *a.Payload
			}
			if a.Timezone != nil {
				current.Timezone = *a.Timezone
			}
			if a.Name != nil {
				current.Name = *a.Name
			}
			if a.Enabled != nil {
				current.Enabled = *a.Enabled
			}
			updated, err := await(ctx, func() (*webhookrelay.Cron, error) {
				return api.UpdateCron(current)
			})
			if err != nil {
				return failed("update schedule "+a.ID, err), nil
			}
			return harness.Data(shapeSchedule(updated)).As("updated schedule %s", updated.Name), nil
		},
	}
}

func fallback(v, def string) string {
	if v == "" {
		return def
	}
	return v
}
