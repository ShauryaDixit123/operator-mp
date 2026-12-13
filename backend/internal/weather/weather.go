// Package weather provides assumed Chicago conditions per calendar month from a
// fixed JSON file. The trips dataset has no weather, so this stands in for it.
package weather

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"strconv"
	"time"
)

//go:embed chicago_seasons.json
var raw []byte

type Condition struct {
	Label       string `json:"label"`
	Description string `json:"description"`
}

type Month struct {
	Condition string  `json:"condition"`
	AvgTempC  float64 `json:"avg_temp_c"`
}

type Table struct {
	City       string               `json:"city"`
	Note       string               `json:"note"`
	Conditions map[string]Condition `json:"conditions"`
	Months     map[string]Month     `json:"months"`
}

func Load() (*Table, error) {
	var t Table
	if err := json.Unmarshal(raw, &t); err != nil {
		return nil, fmt.Errorf("parse weather json: %w", err)
	}
	for m := 1; m <= 12; m++ {
		mo, ok := t.Months[strconv.Itoa(m)]
		if !ok {
			return nil, fmt.Errorf("weather json: month %d missing", m)
		}
		if _, ok := t.Conditions[mo.Condition]; !ok {
			return nil, fmt.Errorf("weather json: month %d uses unknown condition %q", m, mo.Condition)
		}
	}
	return &t, nil
}

func (t *Table) ForMonth(m time.Month) Month {
	return t.Months[strconv.Itoa(int(m))]
}
