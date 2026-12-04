package protocol

// PolicyMode controls what a device does on a policy rule miss.
// Placed in protocol so both client and policy share the wire enum without
// pulling the device policy engine into controller packages.
type PolicyMode string

const (
	PolicyModeNormal PolicyMode = "normal" // prompt for approval on a miss
	PolicyModeBypass PolicyMode = "bypass" // auto-allow everything (dangerous)
)
