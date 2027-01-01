package store

// The queries of a send, for the test of their plans.
const (
	OldQuery        = oldQuery
	BoxQuery        = boxQuery
	TakersQuery     = takersQuery
	UntoldQuery     = untoldQuery
	GotThroughQuery = gotThroughQuery
	RemindersQuery  = remindersQuery
	HoldsQuery      = holdsQuery
	ForgetSleeps    = forgetSleeps
)

var (
	IdleQuery = idleQuery
	NotForMe  = `SELECT 1 FROM messages m WHERE m.id = ? AND ` + notForMe
)
