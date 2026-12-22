package prompts

// SilentFinishContinue keeps a turn going when a call made in the same reply as a silent supervision_finish still needs
// the model (nodeclient silentFinishHook).
func SilentFinishContinue() string { return render("assistant/silent_finish_continue", nil) }
