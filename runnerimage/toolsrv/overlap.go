package toolsrv

import "sort"

// overlapping names the tools whose calls only read what the run holds or
// what is outside it, and keep nothing a later call of another tool depends
// on; what they keep from one call to the next is kept under a lock. The
// server answers their calls side by side, and a harness may send a call of
// one of them beside other such calls of the same reply.
var overlapping = map[string]bool{
	ToolFSRead:           true,
	ToolFSList:           true,
	ToolGrep:             true,
	ToolGlob:             true,
	ToolListInputs:       true,
	ToolReadInput:        true,
	ToolSearchInputs:     true,
	ToolKnowledgeList:    true,
	ToolKnowledgeRead:    true,
	ToolKnowledgeSearch:  true,
	ToolScratchList:      true,
	ToolScratchRead:      true,
	ToolScratchSearch:    true,
	ToolSkillRead:        true,
	ToolVoiceRead:        true,
	ToolWebSearch:        true,
	ToolWebRead:          true,
	ToolRegistrySearch:   true,
	ToolCalendarFeeds:    true,
	ToolCalendarEvents:   true,
	ToolCalendarFreeTime: true,
	ToolBackgroundOutput: true,
}

// alone names the tools whose calls run alone: each changes the run's
// files or state, or holds something one call at a time can use (fetch
// saves a large page to the scratch folder; view_reference hands its call
// an image through the server's state). A harness starts a call of one of
// them only after every call before it in the reply has returned, and
// starts no later call until it has.
var alone = map[string]bool{
	ToolFSWrite:        true,
	ToolScratchWrite:   true,
	ToolRunCommand:     true,
	ToolStopBackground: true,
	ToolChecklist:      true,
	ToolWriteReport:    true,
	ToolExportPDF:      true,
	ToolRenderPreview:  true,
	ToolCheckDesign:    true,
	ToolDocumentPages:  true,
	ToolCropLogo:       true,
	ToolTakePicture:    true,
	ToolDependencyScan: true,
	ToolAIReview:       true,
	ToolEndBlocked:     true,
	ToolFetch:          true,
	ToolViewReference:  true,
}

// Overlapping returns, in name order, the tools of the server whose calls a
// harness may send beside one another. Every other tool of the server runs
// alone.
func Overlapping() []string {
	names := make([]string, 0, len(overlapping))
	for name := range overlapping {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Alone returns, in name order, the tools of the server whose calls run
// alone: a harness that reads the gateway's hints keeps them alone whatever
// they are marked.
func Alone() []string {
	names := make([]string, 0, len(alone))
	for name := range alone {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// readsAlone names the tools that only read, as the protocol's read-only
// mark means it (they change nothing of the run's files, its state or
// anything outside it), yet run alone: each renders, scans or calls a
// model, or hands its call an image through the server's state.
var readsAlone = map[string]bool{
	ToolCheckDesign:    true,
	ToolDocumentPages:  true,
	ToolRenderPreview:  true,
	ToolViewReference:  true,
	ToolDependencyScan: true,
	ToolAIReview:       true,
}

// readOnly reports whether a tool of the server only reads: what its
// listing marks with the protocol's readOnlyHint. Every tool whose calls
// may overlap only reads; of those that run alone, the ones readsAlone
// names do too.
func readOnly(name string) bool { return overlapping[name] || readsAlone[name] }
