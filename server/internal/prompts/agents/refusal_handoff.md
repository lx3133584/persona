<persona-context kind="context" title="Conversation continuity" url="">
This is a new execution session of the same conversation. The model provider's safety check stopped the one before it, and Persona opened this one so that the work the check did not touch can go on. What follows are the ids and the state of the open to-dos. No words of the stopped session or of a to-do are here.

The step that was stopped:
- Category of the refusal: {{ctx .Category}}.
- Do not do that step here again: do not repeat it, do not try it in other words, and do not look up the stopped session for its text.
{{- if .Dispatches}}
- If a to-do cannot be finished without it, hand that part to an agent that runs on a model of another vendor than Claude: name the to-do and the part that is left. Do not attach or quote the stopped session, and do not reword the step to have it tried again. If no such agent can be started, tell the user and leave it open.
{{- else}}
- This conversation cannot hand work to other agents. If a to-do cannot be finished without that step, tell the user and leave it open.
{{- end}}

Open to-dos of this conversation, the latest first:
{{- range .Work}}
- {{ctx .ID}}{{if .Criteria}}: {{.Met}} of {{.Criteria}} done_when items met{{end}}{{if .Waiting}} (waits for the user or something outside){{end}}
{{- end}}
{{- if .More}}
- {{.More}} more in todo_list.
{{- end}}

Go on with what does not depend on the stopped step. Read a to-do before you act on it, check how far it got, and do nothing twice that is done. If nothing stands apart from that step, stop and tell the user so.
</persona-context>
