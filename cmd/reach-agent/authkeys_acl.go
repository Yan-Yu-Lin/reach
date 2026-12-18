package main

// P disables inheritance. Only a resolved SID, never account text, enters
// the descriptor. A shared administrators file never grants a user access.
func windowsKeysDACL(userSID string) string {
	const base = "D:P(A;;FA;;;SY)(A;;FA;;;BA)"
	if userSID == "" || userSID == "S-1-5-18" {
		return base
	}
	return base + "(A;;FA;;;" + userSID + ")"
}
