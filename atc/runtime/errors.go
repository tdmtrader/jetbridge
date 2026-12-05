package runtime

type ExecutableNotFoundError struct {
	Message string
}

func (err ExecutableNotFoundError) Error() string {
	return err.Message
}

// InterceptRefusedError is a runtime turning an intercept away because of how
// it is configured, not because of anything about the caller or the command:
// it would refuse any process in that Container. Its message is written for
// the person who asked, and says what to do instead.
type InterceptRefusedError struct {
	Message string
}

func (err InterceptRefusedError) Error() string {
	return err.Message
}
