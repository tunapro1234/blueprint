package harness

var _ = register(&Descriptor{
	Kind: Agy, Name: "Antigravity CLI", Vendor: "Google", Class: ClassCLI,
	Checked: "1.5.30, 2026-12-13", Binaries: []string{"agy"}, Interactive: true,
	Login: "agy login", Headless: "agy --print <prompt>",
	Resume:   Resume{Continue: "agy --continue", ByID: "agy --conversation <id>", IDFormat: "UUID"},
	MCP:      MCP{Client: true, BPSetup: "bp api config antigravity"},
	Screen:   ScreenFacts{Busy: "statusLine agent_state working or tool_use", Idle: "idle status callback and a readable editor", Dialogs: "sign-in, tool confirmation, pending input and non-insert Vim modes block delivery"},
	Usage:    "Per-session statusLine JSON reports the model, effort and context window.",
	Delivery: []Path{PathTerminal, PathPull},
	Behaviors: map[Behavior]Status{
		BReceiveAtBoundary:  {Partial, PathTerminal, "Requires the bp status line and a recognized composer layout"},
		BNeverInterrupt:     {Partial, PathTerminal, "Busy, blocked and unknown states wait even on forced sends"},
		BConfirmDelivery:    {Partial, PathTerminal, "Screen verification only, no transcript witness"},
		BSurviveCompaction:  {Unknown, "", ""},
		BResume:             {Partial, PathTerminal, "Explicit or observed conversation UUID only for managed revivals"},
		BReportUsage:        {Partial, PathTerminal, "Model and context, no aggregate token collection"},
		BRenameTitle:        {Unsupported, "", ""},
		BIdentityAfterReset: {Unknown, "", ""},
	},
	Sources: []string{"agy --help", "https://antigravity.google/docs/cli/statusline/", "internal/tmux/agy_test.go"},
})
