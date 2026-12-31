package model

// HourSpend is one hour's spend at list price: the hour's start in Unix
// seconds, then US dollars.
type HourSpend [2]float64

// FamilySpend is the spend on one model family that passed through this host,
// oldest hour first. An hour with none is left out.
type FamilySpend struct {
	// Family is the model family, empty for a model of no known family.
	Family string      `json:"family,omitempty"`
	Hours  []HourSpend `json:"hours"`
}

// DayRate is how much of a window one dollar of list-price spend uses on one
// UTC day: the day's start in Unix seconds, then a fraction of the window.
type DayRate [2]float64

// SpendRate is a weekly window's use per dollar as learned from the whole
// pool, oldest day first. A day too thin to learn from is left out and takes
// the rate of the nearest listed day before it, or of the first one.
type SpendRate struct {
	Kind  WindowKind `json:"kind"`
	Scope string     `json:"scope,omitempty"`
	Days  []DayRate  `json:"days"`
}
