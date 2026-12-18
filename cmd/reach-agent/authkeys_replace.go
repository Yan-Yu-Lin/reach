package main

// maxAuthorizedKeysBytes bounds reads; larger files are refused rather than
// truncated (astra P2-05).
const maxAuthorizedKeysBytes = 4 << 20

// keyFileAccount says whose authorized_keys is being rewritten.
type keyFileAccount struct {
	// User is the account that logs in with this file.
	User string
	// Chown: on Unix, chown the new inode to User (root editing another
	// user's file).
	Chown bool
	// Strict: system installs require an explicit Windows target user for
	// per-user key files. All Windows writes require a protected DACL.
	Strict bool
	// GroupReader (Unix): keep the file owned by root but readable by this
	// account's primary group (root:<gid> 0640). Used for a root agent's
	// internal-sshd, which reads the file after dropping to that account
	// (daybreak round 3 P2-D).
	GroupReader string
}
