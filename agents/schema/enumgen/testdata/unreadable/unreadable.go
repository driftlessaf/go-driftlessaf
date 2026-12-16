package unreadable

// Mode is a speed setting.
type Mode string

const prefix = "m-"

// Fast is built from another constant.
const Fast Mode = prefix + "fast"
