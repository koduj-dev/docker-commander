package mcp

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/koduj-dev/docker-commander/internal/store"
)

// Maintenance window tools: let an agent declare (and end) a planned-work
// silence — suppresses alert delivery for a scope and time without turning
// the engine's observation off. See internal/monitor's suppression check in
// emit()/fireHostAlert() for where this actually takes effect. Editing an
// existing window's scope/schedule is REST/UI-only by design: an ad-hoc
// "silence this for now, I'm working on it" / "done, stop silencing" pair is
// the shape that fits an agent call; reshaping a schedule is not.

func (h *handler) registerMaintenanceTools(s *mcpsdk.Server) {
	mcpsdk.AddTool(s, &mcpsdk.Tool{
		Name: "list_maintenance_windows",
		Description: "Active and scheduled maintenance windows — planned-work silences that suppress alert " +
			"delivery (webhook/email) for a host, project, container, rule or severity without turning off " +
			"observation. Alert events still get recorded while a window is active; only their delivery is skipped.",
	}, h.listMaintenanceWindows)

	mcpsdk.AddTool(s, &mcpsdk.Tool{
		Name: "create_maintenance_window",
		Description: "Start a maintenance window: suppress alert delivery for the given scope, right now, for the " +
			"given duration. A reason is required — this silences paging, so why must always be answerable later. " +
			"Every scope field left empty means unrestricted on that dimension; leaving them ALL empty silences everything.",
	}, h.createMaintenanceWindow)

	mcpsdk.AddTool(s, &mcpsdk.Tool{
		Name:        "end_maintenance_window",
		Description: "End a maintenance window early — the work finished ahead of schedule. Does not delete it.",
	}, h.endMaintenanceWindow)
}

type maintenanceWindowOut struct {
	ID         int64    `json:"id"`
	Name       string   `json:"name"`
	Reason     string   `json:"reason"`
	Author     string   `json:"author,omitempty"`
	HostIDs    []int64  `json:"hostIds,omitempty"`
	Project    string   `json:"project,omitempty"`
	Container  string   `json:"container,omitempty"`
	RuleID     *int64   `json:"ruleId,omitempty"`
	Severities []string `json:"severities,omitempty"`
	Recurring  bool     `json:"recurring"`
	StartsAt   string   `json:"startsAt"`
	EndsAt     string   `json:"endsAt,omitempty"`
	// Recurring-only schedule fields, so a caller listing a recurring window
	// (created via the UI or REST — this tool set never creates one itself)
	// can actually explain when it runs rather than just that it's recurring.
	Weekdays    []int  `json:"weekdays,omitempty"`
	TimeOfDay   string `json:"timeOfDay,omitempty"`
	DurationMin int    `json:"durationMin,omitempty"`
	Timezone    string `json:"timezone,omitempty"`
	Active      bool   `json:"active"`
	Ended       bool   `json:"ended"`
}

func toMaintenanceWindowOut(w store.MaintenanceWindow) maintenanceWindowOut {
	out := maintenanceWindowOut{
		ID: w.ID, Name: w.Name, Reason: w.Reason, Author: w.Author,
		HostIDs: w.HostIDs, Project: w.Project, Container: w.Container, RuleID: w.RuleID, Severities: w.Severities,
		Recurring: w.Recurring, StartsAt: w.StartsAt.Format(time.RFC3339),
		TimeOfDay: w.TimeOfDay, DurationMin: w.DurationMin, Timezone: w.Timezone,
		Active: w.Active(time.Now()), Ended: w.Ended,
	}
	if !w.EndsAt.IsZero() {
		out.EndsAt = w.EndsAt.Format(time.RFC3339)
	}
	if len(w.Weekdays) > 0 {
		out.Weekdays = make([]int, len(w.Weekdays))
		for i, d := range w.Weekdays {
			out.Weekdays[i] = int(d)
		}
	}
	return out
}

// ---- list_maintenance_windows ----

type listMaintenanceWindowsOut struct {
	Windows []maintenanceWindowOut `json:"windows"`
}

func (h *handler) listMaintenanceWindows(ctx context.Context, req *mcpsdk.CallToolRequest, in struct{}) (*mcpsdk.CallToolResult, listMaintenanceWindowsOut, error) {
	p, err := h.authorize(ctx, req, "alerts", false, 0)
	if err != nil {
		return nil, listMaintenanceWindowsOut{}, err
	}
	all, err := h.deps.Store.ListMaintenanceWindows(ctx)
	if err != nil {
		return nil, listMaintenanceWindowsOut{}, err
	}
	out := listMaintenanceWindowsOut{Windows: []maintenanceWindowOut{}}
	for _, w := range all {
		// Same visibility rule as write access: a window naming a host outside
		// the caller's reach must not even be listed (leaks the host's name
		// and the window's reason otherwise).
		if h.maintenanceWindowHostsAllowed(ctx, p, w.HostIDs, false) {
			out.Windows = append(out.Windows, toMaintenanceWindowOut(w))
		}
	}
	return nil, out, nil
}

// ---- create_maintenance_window ----

type createMaintenanceWindowInput struct {
	Name        string   `json:"name" jsonschema:"a short label for this window"`
	Reason      string   `json:"reason" jsonschema:"why (required) — this suppresses paging, so it must stay explainable"`
	HostIDs     []int64  `json:"host_ids,omitempty" jsonschema:"restrict to these Docker host ids; empty = every host"`
	Project     string   `json:"project,omitempty" jsonschema:"restrict to a compose project (stack) name substring"`
	Container   string   `json:"container,omitempty" jsonschema:"restrict to a container name substring"`
	RuleID      *int64   `json:"rule_id,omitempty" jsonschema:"restrict to one alert rule id"`
	Severities  []string `json:"severities,omitempty" jsonschema:"restrict to these severities (info, warning, critical); empty = every severity"`
	DurationMin int      `json:"duration_min" jsonschema:"how long the window lasts, starting now, in minutes"`
}

func (h *handler) createMaintenanceWindow(ctx context.Context, req *mcpsdk.CallToolRequest, in createMaintenanceWindowInput) (*mcpsdk.CallToolResult, maintenanceWindowOut, error) {
	p, err := h.authorize(ctx, req, "alerts", true, 0)
	if err != nil {
		return nil, maintenanceWindowOut{}, err
	}
	if in.Name == "" {
		return nil, maintenanceWindowOut{}, errors.New("name is required")
	}
	if in.Reason == "" {
		return nil, maintenanceWindowOut{}, errors.New("reason is required")
	}
	if in.DurationMin <= 0 {
		return nil, maintenanceWindowOut{}, errors.New("duration_min must be positive")
	}
	for _, sev := range in.Severities {
		if !validMaintenanceSeverity[sev] {
			return nil, maintenanceWindowOut{}, fmt.Errorf("unknown severity %q (must be info, warning or critical)", sev)
		}
	}
	hostIDs := h.normalizeHostIDs(ctx, in.HostIDs)
	if !h.maintenanceWindowHostsAllowed(ctx, p, hostIDs, true) {
		return nil, maintenanceWindowOut{}, errors.New("cannot scope a maintenance window to a host outside your access")
	}
	now := time.Now()
	win := &store.MaintenanceWindow{
		Name: in.Name, Reason: in.Reason, AuthorID: p.user.ID,
		HostIDs: hostIDs, Project: in.Project, Container: in.Container, RuleID: in.RuleID, Severities: in.Severities,
		StartsAt: now, EndsAt: now.Add(time.Duration(in.DurationMin) * time.Minute),
	}
	id, err := h.deps.Store.CreateMaintenanceWindow(ctx, win)
	if err != nil {
		return nil, maintenanceWindowOut{}, err
	}
	win.ID = id
	h.auditOn(p, h.deps.Store.AuditHostOf(ctx, win.HostIDs), "mcp.maintenance_window.create", in.Name, in.Reason)
	return nil, toMaintenanceWindowOut(*win), nil
}

// ---- end_maintenance_window ----

type endMaintenanceWindowInput struct {
	ID int64 `json:"id" jsonschema:"the maintenance window id, from list_maintenance_windows"`
}

type endMaintenanceWindowOut struct {
	OK bool `json:"ok"`
}

var errNoSuchMaintenanceWindow = errors.New("no such maintenance window, or it belongs to a host outside your access")

func (h *handler) endMaintenanceWindow(ctx context.Context, req *mcpsdk.CallToolRequest, in endMaintenanceWindowInput) (*mcpsdk.CallToolResult, endMaintenanceWindowOut, error) {
	p, err := h.authorize(ctx, req, "alerts", true, 0)
	if err != nil {
		return nil, endMaintenanceWindowOut{}, err
	}
	if in.ID <= 0 {
		return nil, endMaintenanceWindowOut{}, errors.New("id is required")
	}
	win, werr := h.deps.Store.MaintenanceWindowByID(ctx, in.ID)
	if werr != nil || !h.maintenanceWindowHostsAllowed(ctx, p, win.HostIDs, true) {
		return nil, endMaintenanceWindowOut{}, errNoSuchMaintenanceWindow
	}
	if err := h.deps.Store.EndMaintenanceWindow(ctx, in.ID); err != nil {
		return nil, endMaintenanceWindowOut{}, err
	}
	h.auditOn(p, h.deps.Store.AuditHostOf(ctx, win.HostIDs), "mcp.maintenance_window.end", strconv.FormatInt(in.ID, 10), "")
	return nil, endMaintenanceWindowOut{OK: true}, nil
}

// validMaintenanceSeverity is the documented severity enum — the same three
// values AlertRule.Severity and AlertQuery.Severities already use.
var validMaintenanceSeverity = map[string]bool{"info": true, "warning": true, "critical": true}

// normalizeHostIDs canonicalizes every id in place — in particular, the local
// daemon's REAL seeded-row id (whatever autoincrement gave it) becomes the 0
// alias the rest of the app uses, matching what FindActiveMaintenanceWindow
// normalizes an alert event's host id to at match time.
func (h *handler) normalizeHostIDs(ctx context.Context, ids []int64) []int64 {
	for i, id := range ids {
		ids[i] = h.deps.Store.NormalizeHostID(ctx, id)
	}
	return ids
}

// maintenanceWindowHostsAllowed is the MCP-side twin of the REST handler's
// check of the same name: a window naming a host outside the principal's
// reach must be neither creatable, visible, nor endable by them. Empty
// hostIDs ("every host") requires unrestricted host access. hostIDs is
// expected already normalized (see normalizeHostIDs) — callers reading a
// STORED window's ids pass them through here too, as defense in depth.
//
// write selects the alerts grant's write reach (create/end) rather than its
// read reach (list), as on the REST side.
func (h *handler) maintenanceWindowHostsAllowed(ctx context.Context, p *principal, hostIDs []int64, write bool) bool {
	if len(hostIDs) == 0 {
		_, all := h.scopedHostIDs(ctx, p, "alerts", write)
		return all
	}
	for _, id := range hostIDs {
		id := h.deps.Store.NormalizeHostID(ctx, id)
		if p.narrowed("alerts", write, id) != nil {
			return false
		}
		if h.deps.CheckAccess(ctx, p.user, "alerts", write, id) != nil {
			return false
		}
	}
	return true
}
