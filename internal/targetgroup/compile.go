package targetgroup

import (
	"fmt"
	"regexp"
	"time"
	_ "time/tzdata"
	"unicode/utf8"
)

const (
	maxMembers        = 64
	maxRules          = 32
	maxConditionNodes = 128
	maxConditionDepth = 8
	maxDateValues     = 512
	maxNameBytes      = 256
)

// targetIDRE is the frozen account/provider ID grammar. It is duplicated here
// rather than imported so target-group evaluation never depends on credentials.
var targetIDRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// Compiled is an immutable, deep-copied evaluation unit. All fields are
// unexported so callers cannot mutate a published compilation.
type Compiled struct {
	location      *time.Location
	defaultTarget string
	rules         []compiledRule
}

type compiledRule struct {
	id     string
	target string
	when   compiledCondition
}

type compiledCondition struct {
	kind     string
	children []compiledCondition
	weekday  [8]bool
	start    int
	end      int
	dateIn   bool
	dates    map[string]struct{}
}

// Compile validates one group and returns an immutable evaluator. The input is
// copied in full; later mutation of the Group, its slices or its pointer
// fields cannot change evaluation.
func Compile(group Group) (*Compiled, error) {
	if err := validateGroup(group); err != nil {
		return nil, err
	}
	location, err := time.LoadLocation(group.Timezone)
	if err != nil {
		return nil, validationError("timezone", "invalid IANA timezone")
	}

	compiled := &Compiled{
		location:      location,
		defaultTarget: group.DefaultTarget,
		rules:         make([]compiledRule, len(group.Rules)),
	}

	nodes, dates := 0, 0
	for i, rule := range group.Rules {
		condition, err := compileCondition(rule.When, fmt.Sprintf("rules[%d].when", i), 1, &nodes, &dates)
		if err != nil {
			return nil, err
		}
		compiled.rules[i] = compiledRule{id: rule.ID, target: rule.Target, when: condition}
	}
	return compiled, nil
}

func validateGroup(group Group) error {
	if !targetIDRE.MatchString(group.ID) {
		return validationError("id", "invalid id")
	}
	if group.Name != "" && !validName(group.Name) {
		return validationError("name", "invalid display name")
	}
	if group.Timezone == "" || group.Timezone == "Local" {
		return validationError("timezone", "invalid IANA timezone")
	}
	if _, err := time.LoadLocation(group.Timezone); err != nil {
		return validationError("timezone", "invalid IANA timezone")
	}
	if len(group.Members) == 0 {
		return validationError("members", "must not be empty")
	}
	if len(group.Members) > maxMembers {
		return validationError("members", "too many members")
	}
	members := make(map[string]struct{}, len(group.Members))
	for i, member := range group.Members {
		path := fmt.Sprintf("members[%d]", i)
		if !targetIDRE.MatchString(member) {
			return validationError(path, "invalid id")
		}
		if _, duplicate := members[member]; duplicate {
			return validationError(path, "duplicate member")
		}
		members[member] = struct{}{}
	}
	if len(group.Rules) > maxRules {
		return validationError("rules", "too many rules")
	}
	ruleIDs := make(map[string]struct{}, len(group.Rules))
	nodes, dates := 0, 0
	for i, rule := range group.Rules {
		path := fmt.Sprintf("rules[%d]", i)
		if !targetIDRE.MatchString(rule.ID) {
			return validationError(path+".id", "invalid id")
		}
		if _, duplicate := ruleIDs[rule.ID]; duplicate {
			return validationError(path+".id", "duplicate id")
		}
		ruleIDs[rule.ID] = struct{}{}
		if rule.Name != "" && !validName(rule.Name) {
			return validationError(path+".name", "invalid display name")
		}
		if _, ok := members[rule.Target]; !ok {
			return validationError(path+".target", "must reference a member")
		}
		if _, err := compileCondition(rule.When, path+".when", 1, &nodes, &dates); err != nil {
			return err
		}
	}
	if _, ok := members[group.DefaultTarget]; !ok {
		return validationError("default_target", "must reference a member")
	}
	return nil
}

func compileCondition(condition Condition, path string, depth int, nodes, dates *int) (compiledCondition, error) {
	if depth > maxConditionDepth {
		return compiledCondition{}, validationError(path, "nesting too deep")
	}
	*nodes++
	if *nodes > maxConditionNodes {
		return compiledCondition{}, validationError(path, "too many condition nodes")
	}

	present := 0
	if condition.All != nil {
		present++
	}
	if condition.Any != nil {
		present++
	}
	if condition.Weekday != nil {
		present++
	}
	if condition.Time != nil {
		present++
	}
	if condition.Date != nil {
		present++
	}
	if present != 1 {
		return compiledCondition{}, validationError(path, "must contain exactly one condition type")
	}

	switch {
	case condition.All != nil:
		if len(condition.All) == 0 {
			return compiledCondition{}, validationError(path+".all", "must not be empty")
		}
		children := make([]compiledCondition, len(condition.All))
		for i, child := range condition.All {
			compiled, err := compileCondition(child, fmt.Sprintf("%s.all[%d]", path, i), depth+1, nodes, dates)
			if err != nil {
				return compiledCondition{}, err
			}
			children[i] = compiled
		}
		return compiledCondition{kind: "all", children: children}, nil
	case condition.Any != nil:
		if len(condition.Any) == 0 {
			return compiledCondition{}, validationError(path+".any", "must not be empty")
		}
		children := make([]compiledCondition, len(condition.Any))
		for i, child := range condition.Any {
			compiled, err := compileCondition(child, fmt.Sprintf("%s.any[%d]", path, i), depth+1, nodes, dates)
			if err != nil {
				return compiledCondition{}, err
			}
			children[i] = compiled
		}
		return compiledCondition{kind: "any", children: children}, nil
	case condition.Weekday != nil:
		if len(condition.Weekday) == 0 {
			return compiledCondition{}, validationError(path+".weekday", "must not be empty")
		}
		weekday := [8]bool{}
		for i, day := range condition.Weekday {
			itemPath := fmt.Sprintf("%s.weekday[%d]", path, i)
			if day < 1 || day > 7 {
				return compiledCondition{}, validationError(itemPath, "invalid weekday")
			}
			if weekday[day] {
				return compiledCondition{}, validationError(itemPath, "duplicate weekday")
			}
			weekday[day] = true
		}
		return compiledCondition{kind: "weekday", weekday: weekday}, nil
	case condition.Time != nil:
		start, err := parseClock(condition.Time.Start, false)
		if err != nil {
			return compiledCondition{}, validationError(path+".time.start", "invalid start time")
		}
		end, err := parseClock(condition.Time.End, true)
		if err != nil {
			return compiledCondition{}, validationError(path+".time.end", "invalid end time")
		}
		if start == end {
			return compiledCondition{}, validationError(path+".time", "start and end must differ")
		}
		return compiledCondition{kind: "time", start: start, end: end}, nil
	case condition.Date != nil:
		date := condition.Date
		if date.Op != "in" && date.Op != "not_in" {
			return compiledCondition{}, validationError(path+".date.op", "invalid date operator")
		}
		if date.Values == nil {
			return compiledCondition{}, validationError(path+".date.values", "required field")
		}
		*dates += len(date.Values)
		if *dates > maxDateValues {
			return compiledCondition{}, validationError(path+".date.values", "too many date values")
		}
		values := make(map[string]struct{}, len(date.Values))
		for i, value := range date.Values {
			itemPath := fmt.Sprintf("%s.date.values[%d]", path, i)
			if !validDate(value) {
				return compiledCondition{}, validationError(itemPath, "invalid date")
			}
			if _, duplicate := values[value]; duplicate {
				return compiledCondition{}, validationError(itemPath, "duplicate date")
			}
			values[value] = struct{}{}
		}
		return compiledCondition{kind: "date", dateIn: date.Op == "in", dates: values}, nil
	}
	return compiledCondition{}, validationError(path, "must contain exactly one condition type")
}

func parseClock(value string, allowEndOfDay bool) (int, error) {
	if len(value) != 5 || value[2] != ':' || !twoDigits(value[:2]) || !twoDigits(value[3:]) {
		return 0, fmt.Errorf("invalid clock")
	}
	hour := int(value[0]-'0')*10 + int(value[1]-'0')
	minute := int(value[3]-'0')*10 + int(value[4]-'0')
	if hour == 24 && minute == 0 && allowEndOfDay {
		return 24 * 60, nil
	}
	if hour > 23 || minute > 59 {
		return 0, fmt.Errorf("invalid clock")
	}
	return hour*60 + minute, nil
}

func twoDigits(value string) bool {
	return len(value) == 2 && value[0] >= '0' && value[0] <= '9' && value[1] >= '0' && value[1] <= '9'
}

func validDate(value string) bool {
	if len(value) != 10 || value[4] != '-' || value[7] != '-' {
		return false
	}
	parsed, err := time.Parse("2006-01-02", value)
	return err == nil && parsed.Format("2006-01-02") == value
}

func validName(value string) bool {
	if value == "" || len(value) > maxNameBytes || !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if r < 0x20 || (r >= 0x7f && r <= 0x9f) {
			return false
		}
	}
	return true
}
