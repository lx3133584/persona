{{if eq .Language "日本語"}}{{.Owner}}が確認し、送信されました{{if .Edited}}（{{.Owner}}が編集。送った本文は以下）{{end}}：
{{.Text}}

その後の相手の返信はここに転送されません。追加の提案は不要です。{{else if .Language}}{{.Owner}} confirmed and it was sent{{if .Edited}} ({{.Owner}} edited the text; the sent text follows){{end}}:
{{.Text}}

Later replies will not be forwarded here. No further suggestion is needed.{{else}}{{.Owner}}确认了，已经发出{{if .Edited}}（{{.Owner}}改过文字，发出去的是下面这段）{{end}}：
{{.Text}}

对方之后的回复不会转到这里，不用再交建议。{{end}}
