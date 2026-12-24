{{if eq .Language "日本語"}}{{if .Continued}}{{.Owner}}が確認し、既存の Agent に続行指示を送りました（{{.Machine}} の会話 {{.Session}}）{{else}}{{.Owner}}が確認し、Agent が起動しました（{{.Machine}} の会話 {{.Session}}）{{end}}。指示{{if .Edited}}（{{.Owner}}が編集）{{end}}：
{{.Text}}

停止と結果は案件の履歴に記録され、ここには転送されません。今は inbox_suggest に recap だけを渡して要約を更新します。{{else if .Language}}{{if .Continued}}{{.Owner}} confirmed; follow-up instructions were sent to the existing Agent (session {{.Session}} on {{.Machine}}){{else}}{{.Owner}} confirmed; the Agent has started (session {{.Session}} on {{.Machine}}){{end}}. Instructions{{if .Edited}} (edited by {{.Owner}}){{end}}:
{{.Text}}

Its stop and result are recorded on the matter and are not forwarded here. For now call inbox_suggest with recap only to update the summary.{{else}}{{if .Continued}}{{.Owner}}确认了，已向原 Agent 发送后续指令（{{.Machine}} 上的会话 {{.Session}}）{{else}}{{.Owner}}确认了，Agent 已经开了（{{.Machine}} 上的会话 {{.Session}}）{{end}}，指令{{if .Edited}}（{{.Owner}}改过）{{end}}：
{{.Text}}

它停下来和结果会记在这件事的链条上，不会转到这里。现在调 inbox_suggest 只给 recap 更新总结。{{end}}
