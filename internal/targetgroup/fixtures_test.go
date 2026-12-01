package targetgroup

import "fmt"

func peakGroup() Group {
	return Group{
		ID:       "deepseek-auto",
		Name:     "DeepSeek 自动选择",
		Timezone: "Asia/Shanghai",
		Members:  []string{"target-a", "target-b"},
		Rules: []Rule{{
			ID:   "weekday-peak",
			Name: "工作日高峰",
			When: Condition{All: []Condition{
				{Weekday: []int{1, 2, 3, 4, 5}},
				{Date: &DateCondition{Op: "not_in", Values: []string{}}},
				{Any: []Condition{
					{Time: &TimeCondition{Start: "09:00", End: "12:00"}},
					{Time: &TimeCondition{Start: "14:00", End: "18:00"}},
				}},
			}},
			Target: "target-a",
		}},
		DefaultTarget: "target-b",
	}
}

func candidateTimeRule(id, target, start, end string) Rule {
	return Rule{
		ID:     id,
		When:   Condition{Time: &TimeCondition{Start: start, End: end}},
		Target: target,
	}
}

func candidateRulesGroup(timezone string, rules []Rule) Group {
	return Group{
		ID:            "group",
		Timezone:      timezone,
		Members:       []string{"target-a", "target-b"},
		Rules:         rules,
		DefaultTarget: "target-b",
	}
}

func dstWindowGroup() Group {
	return candidateRulesGroup("Australia/Sydney", []Rule{
		candidateTimeRule("dst-window", "target-a", "02:00", "02:30"),
	})
}

func springGapGroup() Group {
	return candidateRulesGroup("Australia/Sydney", []Rule{
		candidateTimeRule("spring-window", "target-a", "01:30", "02:30"),
	})
}

func weekdayNightGroup() Group {
	return candidateRulesGroup("Asia/Shanghai", []Rule{{
		ID: "monday-night",
		When: Condition{All: []Condition{
			{Weekday: []int{1}},
			{Time: &TimeCondition{Start: "23:00", End: "02:00"}},
		}},
		Target: "target-a",
	}})
}

func gooseBayRollbackGroup() Group {
	return candidateRulesGroup("America/Goose_Bay", []Rule{
		candidateTimeRule("late-window", "target-a", "23:30", "23:45"),
	})
}

func gooseBayPreviousSaturdayGroup() Group {
	return candidateRulesGroup("America/Goose_Bay", []Rule{{
		ID: "previous-saturday",
		When: Condition{All: []Condition{
			{Weekday: []int{6}},
			{Date: &DateCondition{Op: "in", Values: []string{"1988-10-29"}}},
			{Time: &TimeCondition{Start: "23:30", End: "23:45"}},
		}},
		Target: "target-a",
	}})
}

func manyEndpointGroup() Group {
	children := make([]Condition, 64)
	for i := range children {
		start := i * 2
		end := start + 1
		children[i] = Condition{Time: &TimeCondition{
			Start: fmt.Sprintf("%02d:%02d", start/60, start%60),
			End:   fmt.Sprintf("%02d:%02d", end/60, end%60),
		}}
	}
	return candidateRulesGroup("UTC", []Rule{{
		ID:     "many-endpoints",
		When:   Condition{Any: children},
		Target: "target-b",
	}})
}
