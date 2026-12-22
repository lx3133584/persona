package prompts

// The supervision digest (RenderSupervise) groups a task's signals and shares their context; its types stay in
// assistant.go.

// superviseTasks keeps the first occurrence's position in the priority-sorted digest.
// A signal without a to-do ID always gets its own entry.
func superviseTasks(entries []SuperviseEntry, dedup bool) [][]SuperviseEntry {
	tasks := make([][]SuperviseEntry, 0, len(entries))
	byID := make(map[string]int)
	for i, e := range entries {
		if dedup && e.ID != "" {
			if at, ok := byID[e.ID]; ok {
				tasks[at] = append(tasks[at], e)
				continue
			}
			byID[e.ID] = len(tasks)
		}
		tasks = append(tasks, entries[i:i+1:i+1])
	}
	for _, task := range tasks {
		if len(task) > 1 {
			shareSuperviseContext(task)
		}
	}
	return tasks
}

// shareSuperviseContext puts the task brief on the first signal and keeps the latest Agent output
// with its source signal. Signal details and evidence remain attached to their signals (superviseViews shows a line once).
func shareSuperviseContext(task []SuperviseEntry) {
	first := &task[0]
	latest := -1
	for i := range task {
		e := &task[i]
		if len(first.DoneWhen) == 0 {
			first.DoneWhen = e.DoneWhen
		}
		if len(first.Criteria) == 0 {
			first.Criteria = e.Criteria
		}
		if first.Asked == "" {
			first.Asked, first.AskedAt, first.AskedCut = e.Asked, e.AskedAt, e.AskedCut
		}
		if first.Started == "" {
			first.Started, first.StartedWhy = e.Started, e.StartedWhy
		}
		if len(first.Dropped) == 0 {
			first.Dropped = e.Dropped
		}
		if first.LastReview == nil {
			first.LastReview = e.LastReview
		}
		if first.Decisions == "" {
			first.Decisions = e.Decisions
		}
		if len(first.Files) == 0 {
			first.Files = e.Files
		}
		if e.Last != "" || e.Closeout != nil {
			if latest < 0 || e.LastAt.After(task[latest].LastAt) ||
				e.LastAt.Equal(task[latest].LastAt) && e.LastFromTurn && !task[latest].LastFromTurn {
				latest = i
			}
		}
	}
	for i := range task {
		if i != latest {
			task[i].Last, task[i].Closeout = "", nil
		}
	}
}
