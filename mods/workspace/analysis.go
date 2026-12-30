package workspace

import (
	"encoding/json"
	"fmt"
	"strings"
)

type measurement struct {
	Tag   string  `json:"tag"`
	Count int64   `json:"count"`
	Min   float64 `json:"min"`
	Max   float64 `json:"max"`
	Mean  float64 `json:"mean"`
	Sigma float64 `json:"sigma"`
}

// The analysis format holds fixed times and summary values. Never persist
// arbitrary result grids or executable statements on this path.
type analysis struct {
	Version   int           `json:"version"`
	Table     string        `json:"table"`
	Kind      string        `json:"kind"`
	Asset     string        `json:"asset"`
	Name      string        `json:"name,omitempty"`
	Time      string        `json:"time"`
	Value     string        `json:"value"`
	Aggregate string        `json:"aggregate"`
	Interval  int64         `json:"interval"`
	Start     int64         `json:"start"`
	End       int64         `json:"end"`
	Shift     int64         `json:"shift"`
	Zone      string        `json:"zone"`
	Captured  int64         `json:"captured"`
	Notes     string        `json:"notes"`
	Stats     []measurement `json:"stats"`
	Prior     []measurement `json:"prior,omitempty"`
}

func normalizeAnalysis(content string) (string, error) {
	var a analysis
	invalid := fmt.Errorf("%w: invalid analysis summary or time range", ErrInvalid)
	decoder := json.NewDecoder(strings.NewReader(content))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&a); err != nil || !json.Valid([]byte(content)) {
		return "", invalid
	}
	if a.Version != 1 || a.Table == "" || a.Kind == "" || a.Time == "" || a.Value == "" || a.Zone == "" ||
		a.Start < a.Shift || a.End <= a.Start || a.End > 9223372036854 || a.Captured < 1 || a.Captured > 9223372036854 ||
		len(a.Notes) > 16000 || len(a.Asset) > 2048 || len(a.Table) > 2048 || len(a.Zone) > 128 ||
		len(a.Stats) == 0 || len(a.Stats) > 6 {
		return "", invalid
	}
	if (a.Kind == "TAG") != (a.Name != "") || a.Kind != "TAG" && (len(a.Stats) != 1 || a.Stats[0].Tag != a.Value) {
		return "", invalid
	}
	switch a.Aggregate {
	case "avg", "min", "max", "sum", "count", "raw":
	default:
		return "", invalid
	}
	switch a.Interval {
	case 1000, 10000, 60000, 300000, 900000, 3600000, 21600000:
	default:
		return "", invalid
	}
	switch a.Shift {
	case 0:
		if len(a.Prior) != 0 {
			return "", invalid
		}
	case 86400000, 604800000:
		if len(a.Prior) != len(a.Stats) {
			return "", invalid
		}
	default:
		return "", invalid
	}
	seen := map[string]bool{}
	valid := func(m measurement) bool {
		return m.Tag != "" && len(m.Tag) <= 4096 && m.Count >= 0 && m.Count <= 9007199254740991 && m.Min <= m.Max && m.Sigma >= 0
	}
	for i, row := range a.Stats {
		if !valid(row) || seen[row.Tag] {
			return "", invalid
		}
		seen[row.Tag] = true
		if a.Shift > 0 && (a.Prior[i].Tag != row.Tag || !valid(a.Prior[i])) {
			return "", invalid
		}
	}
	b, err := json.Marshal(a)
	return string(b), err
}
