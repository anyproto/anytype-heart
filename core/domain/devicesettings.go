package domain

// DeviceSettings is what the user set for one device of the account. It is
// kept in the account Object and synced between the devices.
type DeviceSettings struct {
	// Name is the nickname, "" when none is set
	Name string
	// Hidden: the user took the device off the device list
	Hidden bool
}
