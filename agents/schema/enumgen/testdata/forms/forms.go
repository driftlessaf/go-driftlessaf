package forms

// Size is a shirt size.
type Size string

// Small fits most children.
const Small Size = "S"

const (
	Medium Size = Size("M") // Fits most adults
	Large  Size = "L"
)

// Huge is written as a conversion.
const Huge = Size("XL")
