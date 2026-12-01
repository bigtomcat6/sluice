package credentials

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"sluice/internal/platform"
	"sluice/internal/routepolicy"
	"sluice/internal/targetgroup"
)

// ConversionReportName is the conversion report file written next to
// router.json during the v5 upgrade. It contains IDs and names only.
const ConversionReportName = "router-v5-conversion.json"

// ScheduleOrigin records one target group rule that a converted schedule
// represents.
type ScheduleOrigin struct {
	Group string `json:"group"`
	Rule  string `json:"rule"`
}

// ConvertedRoute is the route list and attempts a link received during the
// conversion.
type ConvertedRoute struct {
	Route    []routepolicy.Card `json:"route"`
	Attempts int                `json:"attempts"`
}

// ConversionReport explains what the v4→v5 conversion changed. It never
// carries credentials.
type ConversionReport struct {
	FromVersion     int                         `json:"from_version"`
	ConvertedAt     time.Time                   `json:"converted_at"`
	DroppedMembers  map[string][]string         `json:"dropped_members"`
	UnusedFailover  map[string][]string         `json:"unused_failover"`
	MergedSchedules map[string][]ScheduleOrigin `json:"merged_schedules"`
	Routes          map[string]ConvertedRoute   `json:"routes"`
}

// ConvertRouterToV5 turns a parsed version 1-4 document into a version 5
// document: target groups become schedules plus rules groups, failover
// candidates join the route list, and deprecated fields are dropped. current
// maps a link ID to its verified current provider; an invalid entry is treated
// as no selection. The target stays version 5; ConvertRouterToV6 adds protocols.
const routerVersionV5 = 5

func ConvertRouterToV5(doc RouterDocument, current map[string]string, now time.Time) (RouterDocument, ConversionReport, error) {
	report := ConversionReport{
		FromVersion:     doc.Version,
		ConvertedAt:     now,
		DroppedMembers:  map[string][]string{},
		UnusedFailover:  map[string][]string{},
		MergedSchedules: map[string][]ScheduleOrigin{},
		Routes:          map[string]ConvertedRoute{},
	}
	converted := doc
	converted.Version = routerVersionV5
	converted.TargetGroups = nil
	converted.Schedules = nil
	converted.Groups = nil
	// Keep an explicit empty slice: a nil Links marshals as null, which the
	// strict document shape rejects.
	converted.Links = make([]RouterLink, len(doc.Links))
	copy(converted.Links, doc.Links)
	for i := range converted.Links {
		converted.Links[i].Failover = nil
		converted.Links[i].TargetGroup = nil
		converted.Links[i].Providers = nil
		converted.Links[i].Route = nil
		converted.Links[i].Attempts = 0
	}

	converter := scheduleConverter{
		usedIDs:   map[string]struct{}{},
		usedNames: map[string]int{},
		byKey:     map[string]string{},
		origins:   map[string][]ScheduleOrigin{},
	}
	if doc.TargetGroups != nil {
		for _, tg := range *doc.TargetGroups {
			if len(tg.Members) > 0 {
				report.DroppedMembers[tg.ID] = append([]string{}, tg.Members...)
			}
			group := routepolicy.Group{ID: tg.ID, Name: tg.Name, Kind: routepolicy.KindRules, Rules: []routepolicy.Rule{}}
			for _, rule := range tg.Rules {
				group.Rules = append(group.Rules, routepolicy.Rule{
					ID:   rule.ID,
					If:   converter.scheduleFor(tg, rule),
					Then: routepolicy.Card{Provider: rule.Target},
				})
			}
			group.Else = &routepolicy.Card{Provider: tg.DefaultTarget}
			converted.Groups = append(converted.Groups, group)
		}
	}
	for id, list := range converter.origins {
		if len(list) >= 2 {
			report.MergedSchedules[id] = list
		}
	}
	converted.Schedules = converter.schedules

	for i, link := range doc.Links {
		var route []routepolicy.Card
		if link.TargetGroup != nil && *link.TargetGroup != "" {
			route = append(route, routepolicy.Card{Group: *link.TargetGroup})
		} else if provider, ok := current[link.ID]; ok && providerSupportsModel(doc, provider, link.Model) {
			route = append(route, routepolicy.Card{Provider: provider})
		}
		attempts := routepolicy.MinAttempts
		if link.Failover != nil && link.Failover.Enabled {
			attempts = routepolicy.DefaultAttempts
			for _, candidate := range link.Failover.Providers {
				if slices.ContainsFunc(route, func(card routepolicy.Card) bool {
					return card.Provider == candidate
				}) {
					continue
				}
				route = append(route, routepolicy.Card{Provider: candidate})
			}
		} else if link.Failover != nil && len(link.Failover.Providers) > 0 {
			report.UnusedFailover[link.ID] = append([]string{}, link.Failover.Providers...)
		}
		converted.Links[i].Route = route
		converted.Links[i].Attempts = attempts
		report.Routes[link.ID] = ConvertedRoute{Route: route, Attempts: attempts}
	}
	return converted, report, nil
}

func providerSupportsModel(doc RouterDocument, providerID, model string) bool {
	for _, p := range doc.Providers {
		if p.ID != providerID {
			continue
		}
		return slices.ContainsFunc(p.Models, func(row RouterProviderModel) bool { return row.Model == model })
	}
	return false
}

// scheduleConverter collects one schedule per distinct {timezone, when} pair,
// deriving stable IDs and unique display names.
type scheduleConverter struct {
	schedules []routepolicy.Schedule
	usedIDs   map[string]struct{}
	usedNames map[string]int
	byKey     map[string]string
	origins   map[string][]ScheduleOrigin
}

func (c *scheduleConverter) scheduleFor(tg targetgroup.Group, rule targetgroup.Rule) string {
	whenBytes, err := json.Marshal(rule.When)
	if err != nil {
		whenBytes = []byte("null")
	}
	key := tg.Timezone + "\x00" + string(whenBytes)
	if id, ok := c.byKey[key]; ok {
		c.origins[id] = append(c.origins[id], ScheduleOrigin{Group: tg.ID, Rule: rule.ID})
		return id
	}

	base := rule.Name
	if base == "" {
		base = rule.ID
	}
	name := base
	if count := c.usedNames[base]; count > 0 {
		name = fmt.Sprintf("%s %d", base, count+1)
	}
	c.usedNames[base] = c.usedNames[base] + 1

	id := uniqueScheduleID(tg.ID+"-"+rule.ID, c.usedIDs)
	c.usedIDs[id] = struct{}{}
	c.byKey[key] = id
	c.origins[id] = []ScheduleOrigin{{Group: tg.ID, Rule: rule.ID}}
	c.schedules = append(c.schedules, routepolicy.Schedule{
		ID:       id,
		Name:     name,
		Timezone: tg.Timezone,
		When:     copyCondition(rule.When, whenBytes),
	})
	return id
}

// uniqueScheduleID derives a schedule ID inside the account id grammar: at
// most 64 bytes, made unique with numeric suffixes.
func uniqueScheduleID(base string, used map[string]struct{}) string {
	const maxIDBytes = 64
	id := base
	if len(id) > maxIDBytes {
		id = id[:maxIDBytes]
	}
	for n := 1; ; n++ {
		if _, clash := used[id]; !clash {
			return id
		}
		suffix := fmt.Sprintf("-%d", n)
		room := maxIDBytes - len(suffix)
		candidate := base
		if len(candidate) > room {
			candidate = candidate[:room]
		}
		id = candidate + suffix
	}
}

func copyCondition(when targetgroup.Condition, encoded []byte) targetgroup.Condition {
	var copied targetgroup.Condition
	if json.Unmarshal(encoded, &copied) == nil {
		return copied
	}
	return when
}

// WriteConversionReport atomically writes the conversion report next to
// router.json with private permissions. An existing report is replaced. The
// atomic writer's post-rename directory sync warning is retried through the
// same owner; a report whose durability still cannot be confirmed is returned
// as an error even though the rename may have committed.
func WriteConversionReport(dir string, r ConversionReport) error {
	result, err := writeConversionReport(dir, r)
	if err != nil {
		return err
	}
	if len(result.Warnings) == 0 {
		return nil
	}
	return syncConversionReport(dir)
}

func writeConversionReport(dir string, r ConversionReport) (AccountWriteResult, error) {
	raw, err := json.Marshal(r)
	if err != nil {
		return AccountWriteResult{}, routerError("conversion", "could not encode")
	}
	return writeAccountsAtomic(context.Background(), filepath.Join(dir, ConversionReportName), raw)
}

// EnsureConversionReport is the upgrade transaction's report barrier. It
// writes a missing report before the router commit and confirms the file and
// its parent directory synchronization. A retry whose report describes the
// same conversion keeps the existing bytes and converted_at and only syncs that
// file, so an interrupted upgrade does not rewrite history. A different,
// corrupt, symlinked or unsafe report is a conflict and is never overwritten.
func EnsureConversionReport(dir string, r ConversionReport) error {
	existing, _, ok, err := ReadConversionReport(dir)
	if err != nil {
		return err
	}
	if !ok {
		return WriteConversionReport(dir, r)
	}
	if !conversionReportsEqual(existing, r) {
		return routerError("conversion", "conversion report conflicts with an existing report")
	}
	return syncConversionReport(dir)
}

// conversionReportsEqual compares the old report's semantic fields. The
// converted_at instant records when the first attempt ran; retries and timezone
// spellings must not turn the same conversion into a conflict.
func conversionReportsEqual(a, b ConversionReport) bool {
	if a.FromVersion != b.FromVersion {
		return false
	}
	if !maps.EqualFunc(a.DroppedMembers, b.DroppedMembers, func(x, y []string) bool {
		return slices.Equal(x, y)
	}) {
		return false
	}
	if !maps.EqualFunc(a.UnusedFailover, b.UnusedFailover, func(x, y []string) bool {
		return slices.Equal(x, y)
	}) {
		return false
	}
	if !maps.EqualFunc(a.MergedSchedules, b.MergedSchedules, func(x, y []ScheduleOrigin) bool {
		return slices.Equal(x, y)
	}) {
		return false
	}
	return maps.EqualFunc(a.Routes, b.Routes, func(x, y ConvertedRoute) bool {
		return x.Attempts == y.Attempts && slices.Equal(x.Route, y.Route)
	})
}

func syncConversionReport(dir string) error {
	path := filepath.Join(dir, ConversionReportName)
	if err := platform.VerifyPrivateFile(path); err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return syncAccountsDir(dir)
}

// ReadConversionReport reads the conversion report from dir. The second
// result is the raw bytes for digesting; ok reports existence.
func ReadConversionReport(dir string) (ConversionReport, []byte, bool, error) {
	path := filepath.Join(dir, ConversionReportName)
	raw, err := platform.ReadPrivateFile(path, maxAccountsFileBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ConversionReport{}, nil, false, nil
		}
		return ConversionReport{}, nil, false, mapSourceError(err)
	}
	var report ConversionReport
	if err := json.Unmarshal(raw, &report); err != nil {
		return ConversionReport{}, raw, true, routerError("conversion", "invalid conversion report")
	}
	return report, raw, true, nil
}
