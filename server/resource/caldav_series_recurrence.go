package resource

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-ical"
	"github.com/teambition/rrule-go"
)

const (
	maxSeriesCalendarBytes = 1 << 20
	maxSeriesRuleInstances = 100_000
)

func decodeSeriesCalendar(data []byte) (*ical.Calendar, error) {
	if len(data) == 0 || len(data) > maxSeriesCalendarBytes {
		return nil, errors.New("calendar data must be between 1 byte and 1 MiB")
	}
	decoder := ical.NewDecoder(bytes.NewReader(data))
	calendar, err := decoder.Decode()
	if err != nil {
		return nil, err
	}
	if _, err := decoder.Decode(); !errors.Is(err, io.EOF) {
		return nil, errors.New("expected a single VCALENDAR")
	}
	if itipProp(calendar.Props.Get("VERSION")) != "2.0" || itipProp(calendar.Props.Get("PRODID")) == "" || calendar.Props.Get("METHOD") != nil {
		return nil, errors.New("calendar object requires VERSION:2.0 and PRODID without METHOD")
	}
	return calendar, nil
}

func seriesMaster(calendar *ical.Calendar) (*ical.Component, string, error) {
	var master *ical.Component
	var uid string
	for _, component := range calendar.Children {
		switch component.Name {
		case ical.CompTimezone:
			continue
		case ical.CompEvent:
		default:
			return nil, "", errors.New("series must contain only VEVENT and VTIMEZONE components")
		}
		candidate, err := component.Props.Text(ical.PropUID)
		if err != nil || candidate == "" || len(candidate) > 500 || len(component.Props[ical.PropUID]) != 1 || (uid != "" && candidate != uid) {
			return nil, "", errors.New("all events must share one valid UID")
		}
		uid = candidate
		if recurrence := component.Props.Get(ical.PropRecurrenceID); recurrence != nil {
			if len(component.Props[ical.PropRecurrenceID]) != 1 || recurrence.Params.Get("RANGE") != "" {
				return nil, "", errors.New("series with ranged or duplicate recurrence overrides cannot be split")
			}
			continue
		}
		if master != nil {
			return nil, "", errors.New("series has more than one master event")
		}
		master = component
	}
	if master == nil || len(master.Props[ical.PropDateTimeStart]) != 1 {
		return nil, "", errors.New("series requires one master event with DTSTART")
	}
	if len(master.Props[ical.PropRecurrenceRule]) > 1 || master.Props.Get("EXRULE") != nil {
		return nil, "", errors.New("series has unsupported recurrence rules")
	}
	return master, uid, nil
}

func validateSuccessorRule(master *ical.Component, start time.Time) error {
	rule := master.Props.Get(ical.PropRecurrenceRule)
	if rule == nil {
		return nil
	}
	options, err := rrule.StrToROptionInLocation(rule.Value, start.Location())
	if err != nil {
		return err
	}
	options.Dtstart = start
	// Only the first occurrence matters for RFC 5545 DTSTART consistency.
	options.Until = start
	recurrence, err := rrule.NewRRule(*options)
	if err != nil {
		return err
	}
	if first, ok := recurrence.Iterator()(); !ok || !first.Equal(start) {
		return errors.New("successor DTSTART does not match its recurrence rule")
	}
	return nil
}

func retainSeriesTimezones(calendar, other *ical.Calendar) error {
	available := make(map[string]*ical.Component)
	for _, component := range other.Children {
		if component.Name == ical.CompTimezone {
			available[itipProp(component.Props.Get(ical.PropTimezoneID))] = component
		}
	}
	present := make(map[string]bool)
	for _, component := range calendar.Children {
		if component.Name == ical.CompTimezone {
			id := itipProp(component.Props.Get(ical.PropTimezoneID))
			if id == "" || present[id] {
				return errors.New("calendar has missing or duplicate VTIMEZONE identifiers")
			}
			present[id] = true
		}
	}
	for _, component := range calendar.Children {
		if component.Name != ical.CompEvent {
			continue
		}
		for _, properties := range component.Props {
			for _, property := range properties {
				id := property.Params.Get(ical.PropTimezoneID)
				if id == "" || present[id] {
					continue
				}
				definition := available[id]
				if definition == nil {
					return fmt.Errorf("missing VTIMEZONE for %s", id)
				}
				calendar.Children = append(calendar.Children, definition)
				present[id] = true
			}
		}
	}
	return nil
}

// truncateCalendarSeries keeps the original DTSTART and all recurrence
// identities before the selected slot. In particular, an override's moved
// DTSTART does not decide which side of the split it belongs to.
func truncateCalendarSeries(ctx context.Context, calendar *ical.Calendar, master *ical.Component, slot string, now time.Time) (time.Time, error) {
	startProp := master.Props.Get(ical.PropDateTimeStart)
	start, err := startProp.DateTime(time.UTC)
	if err != nil {
		return time.Time{}, err
	}
	id := *startProp
	id.Value = slot
	if (len(slot) == 8) != (len(startProp.Value) == 8) ||
		(strings.HasSuffix(slot, "Z") != strings.HasSuffix(startProp.Value, "Z")) {
		return time.Time{}, errors.New("recurrence_id must use the original DTSTART value form")
	}
	cut, err := id.DateTime(start.Location())
	if err != nil || !cut.After(start) {
		return time.Time{}, errors.New("split point must follow the original DTSTART")
	}
	// Go normalizes nonexistent local wall-clock times across a DST gap.
	// A normalized time is not the recurrence identifier the caller supplied.
	if len(slot) == 15 && cut.Format("20060102T150405") != slot {
		return time.Time{}, errors.New("recurrence_id is not a valid local time")
	}
	rule := master.Props.Get(ical.PropRecurrenceRule)
	if rule == nil && len(master.Props[ical.PropRecurrenceDates]) == 0 {
		return time.Time{}, errors.New("source event is not recurring")
	}
	if strings.EqualFold(itipProp(master.Props.Get("STATUS")), "CANCELLED") {
		return time.Time{}, errors.New("cancelled series cannot be split")
	}

	inRule, err := truncateCalendarRule(ctx, rule, start, cut, startProp)
	if err != nil {
		return time.Time{}, err
	}
	inDates, err := trimSeriesDates(master.Props, ical.PropRecurrenceDates, start.Location(), cut)
	if err != nil {
		return time.Time{}, err
	}
	excluded, err := trimSeriesDates(master.Props, ical.PropExceptionDates, start.Location(), cut)
	if err != nil {
		return time.Time{}, err
	}
	var selectedOverride bool
	retained := calendar.Children[:0]
	for _, component := range calendar.Children {
		recurrence := component.Props.Get(ical.PropRecurrenceID)
		if component.Name != ical.CompEvent || recurrence == nil {
			retained = append(retained, component)
			continue
		}
		original, err := recurrence.DateTime(start.Location())
		if err != nil {
			return time.Time{}, err
		}
		switch {
		case original.Before(cut):
			retained = append(retained, component)
		case original.Equal(cut) && !selectedOverride && !strings.EqualFold(itipProp(component.Props.Get("STATUS")), "CANCELLED"):
			// The supplied successor replaces the selected occurrence.
			selectedOverride = true
		default:
			return time.Time{}, errors.New("resolve later, duplicate, or cancelled detached occurrences before splitting")
		}
	}
	if !selectedOverride && (excluded || (!inRule && !inDates)) {
		return time.Time{}, errors.New("split point is not an occurrence of the source series")
	}
	calendar.Children = retained
	sequence := 0
	if prop := master.Props.Get("SEQUENCE"); prop != nil {
		sequence, err = strconv.Atoi(prop.Value)
		if err != nil || sequence < 0 || sequence >= 2147483647 {
			return time.Time{}, errors.New("source event has invalid SEQUENCE")
		}
	}
	sequenceProp := ical.NewProp("SEQUENCE")
	sequenceProp.Value = strconv.Itoa(sequence + 1)
	master.Props.Set(sequenceProp)
	master.Props.SetDateTime("DTSTAMP", now.UTC())
	master.Props.SetDateTime("LAST-MODIFIED", now.UTC())
	return cut, nil
}

func truncateCalendarRule(ctx context.Context, rule *ical.Prop, start, cut time.Time, originalStart *ical.Prop) (bool, error) {
	if rule == nil {
		return false, nil
	}
	options, err := rrule.StrToROptionInLocation(rule.Value, start.Location())
	if err != nil {
		return false, err
	}
	originalUntil := options.Until
	options.Dtstart = start
	// Bound expansion to the cut. Dense rules also have an iteration budget.
	if originalUntil.IsZero() || cut.Before(originalUntil) {
		options.Until = cut
	}
	if options.Freq >= rrule.HOURLY {
		step := time.Hour
		switch options.Freq {
		case rrule.MINUTELY:
			step = time.Minute
		case rrule.SECONDLY:
			step = time.Second
		}
		if options.Until.Sub(start)/step/time.Duration(max(1, options.Interval)) > maxSeriesRuleInstances {
			return false, errors.New("split point exceeds the recurrence expansion limit")
		}
	}
	recurrence, err := rrule.NewRRule(*options)
	if err != nil {
		return false, err
	}
	next := recurrence.Iterator()
	var atCut bool
	var count int
	for occurrence, ok := next(); ok; occurrence, ok = next() {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if count == 0 && !occurrence.Equal(start) {
			return false, errors.New("source DTSTART does not match its recurrence rule")
		}
		if !occurrence.Before(cut) {
			atCut = occurrence.Equal(cut)
			break
		}
		count++
		if count >= maxSeriesRuleInstances {
			return false, errors.New("split point exceeds the recurrence expansion limit")
		}
	}
	if count == 0 {
		return false, errors.New("recurrence rule has no occurrences before the split")
	}
	if (!originalUntil.IsZero() && originalUntil.Before(cut)) || (options.Count > 0 && count >= options.Count) {
		return false, nil
	}
	until := cut.Add(-time.Second).UTC().Format("20060102T150405Z")
	switch {
	case len(originalStart.Value) == 8:
		until = cut.AddDate(0, 0, -1).Format("20060102")
	case len(originalStart.Value) == 15 && originalStart.Params.Get(ical.PropTimezoneID) == "":
		until = cut.Add(-time.Second).Format("20060102T150405")
	}
	parts := strings.Split(rule.Value, ";")
	kept := parts[:0]
	for _, part := range parts {
		key, _, _ := strings.Cut(part, "=")
		if key != "COUNT" && key != "UNTIL" {
			kept = append(kept, part)
		}
	}
	rule.Value = strings.Join(append(kept, "UNTIL="+until), ";")
	return atCut, nil
}

func trimSeriesDates(props ical.Props, name string, location *time.Location, cut time.Time) (bool, error) {
	var atCut bool
	var retained []ical.Prop
	for _, property := range props[name] {
		var values []string
		for value := range strings.SplitSeq(property.Value, ",") {
			date := property
			date.Value = value
			if name == ical.PropRecurrenceDates && property.ValueType() == ical.ValuePeriod {
				date.Value, _, _ = strings.Cut(value, "/")
				date.Params = ical.Params{}
				date.Params.Set(ical.PropTimezoneID, property.Params.Get(ical.PropTimezoneID))
			}
			when, err := date.DateTime(location)
			if err != nil {
				return false, fmt.Errorf("invalid %s: %w", name, err)
			}
			atCut = atCut || when.Equal(cut)
			if when.Before(cut) {
				values = append(values, value)
			}
		}
		if len(values) > 0 {
			property.Value = strings.Join(values, ",")
			retained = append(retained, property)
		}
	}
	if len(retained) == 0 {
		props.Del(name)
	} else {
		props[name] = retained
	}
	return atCut, nil
}
