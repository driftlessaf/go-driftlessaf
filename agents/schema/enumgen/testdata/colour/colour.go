package colour

// Colour is a traffic light colour.
type Colour string

const (
	// Red means stop.
	Red     Colour = "RED"
	Green   Colour = "GREEN" // Go
	Unknown Colour = "UNKNOWN"
)

// Other is not a Colour.
const Other = "OTHER"
