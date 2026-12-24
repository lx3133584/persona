package ownerasks

import (
	"strings"
	"unicode/utf8"

	"github.com/nwverse/persona/server/internal/lazyre"
)

var (
	// recurringCreateRe matches explicit recurring/scheduled phrasing in
	// Chinese, English, and Japanese. Matched only against hub-vouched text from
	// the owner's current turn, never against tool outputs or earlier turns.
	recurringCreateRe = lazyre.New(`(?i)` + strings.Join([]string{
		// Chinese recurrence / routine / scheduled phrasing
		`每(?:天|日|周|星期|礼拜|月|年|小时|半小时|分钟|隔|逢|个?(?:工作日|周末|周[一二三四五六七日天]|星期[一二三四五六七日天]|月|小时|分钟)|[一二三四五六七八九十两\d]+\s*(?:分钟|分|小时|个小时|天|日|周|星期|个月|月))`, // i18n-ignore: matches owner's Chinese recurring request
		`定时(?:任务|检查|巡检|发|推送|提醒|运行|执行|汇报|总结|刷新|更新|看|查|跑|拉取|同步|整理|通知|早报|晚报|日报|周报|月报)`,                                                           // i18n-ignore: matches owner's Chinese recurring request
		`周期(?:任务|性|巡检|检查|执行|运行)`,                    // i18n-ignore: matches owner's Chinese recurring request
		`定期|例行(?:任务|检查|巡检)?|循环(?:任务|执行|运行)`,         // i18n-ignore: matches owner's Chinese recurring request
		`工作日.{0,6}(?:点|\d{1,2}:\d{2}|早|晚|上午|下午|定时)`, // i18n-ignore: matches owner's Chinese recurring request
		// A frequency asked as a span plus a count ("至少一个小时要去巡视一遍", "一小时巡检一次",
		// "两个小时看一次"): the owner names how often, in words no 每/定时/定期 prefix carries.  The span
		// carries no 内/之后, so a one-off ("一小时内看一遍", "一小时之后看一次") still reads as one, and
		// the count (一次/一遍/一趟/一回) is what makes it a frequency at all.
		`(?:至少|最少|起码)?\s*(?:\d+|[一二两三四五六七八九十半几]+)\s*个?\s*(?:小时|钟头|分钟|天|日|周|星期)\s*(?:至少|要|需要|得|就|都|必须)?\s*(?:去|来|帮我|帮忙|给我)?\s*(?:巡|检查|查|看|盯|跑|扫|过)[^\n。！？!?]{0,8}?(?:一次|一遍|一趟|一回)`, // i18n-ignore: matches owner's Chinese frequency request
		`(?:\d+|[一二两三四五六七八九十半几]+)\s*个?\s*(?:小时|钟头|分钟|天|日|周)\s*(?:一次|一遍|一趟|一回)`,                                                                                                    // i18n-ignore: matches owner's Chinese frequency request
		`(?:每|隔)\s*(?:\d+|[一二两三四五六七八九十半几]+)?\s*个?\s*(?:小时|钟头|分钟|半天|天|日|周|月)[^\n。！？!?]{0,12}?(?:一次|一遍|一趟|一回)`,                                                                      // i18n-ignore: matches owner's Chinese frequency request
		// English recurrence / routine / cron phrasing
		`\bevery\s+(?:day|morning|evening|night|afternoon|noon|hour|minute|week|weekday|workday|weekend|month|year|mon|monday|tue|tues|tuesday|wed|wednesday|thu|thur|thurs|thursday|fri|friday|sat|saturday|sun|sunday|other\s+\w+|\d+\s*(?:m|min|mins|minute|minutes|h|hr|hrs|hour|hours|d|day|days|w|wk|wks|week|weeks)|half\s+(?:an\s+)?hour)\b`,
		`\b(?:daily|weekly|monthly|yearly|annually|hourly|weekdays|workdays|recurring|periodically|periodic|cron|routine|routines)\b`,
		`\brepeat(?:s|ing)?\s+(?:every|daily|weekly|hourly|monthly|on)\b`,
		`@(?:hourly|daily|weekly|monthly|yearly)\b`,
		// Japanese recurrence / routine phrasing
		`毎日|毎週|毎月|毎年|毎時|毎朝|毎晩|毎夜|定期的|定期(?:実行|タスク|確認|チェック|通知|報告|更新|巡回)|ルーティン|繰り返し|平日.{0,6}(?:時|\d{1,2}:\d{2})|\d+\s*(?:分|時間|日|週)(?:ごと|おき)`, // i18n-ignore: matches owner's Japanese recurring request
	}, `|`))

	// recurringEditActionRe matches explicit modification or re-enable
	// verbs in the current turn. Creation-only phrasing ("每天帮我发早报") does
	// not match so a create request cannot silently authorize editing another task.
	recurringEditActionRe = lazyre.New(`(?i)` + strings.Join([]string{
		`改(?:成|为|到|一下|下|掉|写|动|改)?|修改|调整|调(?:到|成|为|早|晚)|换(?:成|到|为)|更新|变更|重设|重新(?:设置|配置|开启|打开|启用)|设(?:成|为)|开启|打开|启用|恢复|重开|重启|加上|加入|添加|增加|补充|删掉|去掉|移除|清除|取消|切换|推迟|提前|延长|缩短|每次都?推|只在.{0,8}推`, // i18n-ignore: matches owner's Chinese edit verb
		`\b(?:change|changes|changing|update|updates|updating|edit|edits|editing|modify|modifies|modifying|adjust|adjusts|adjusting|switch|switches|switching|move|moves|moving|shift|reschedule|reschedules|rescheduling|reconfigure|configure|enable|re-enable|reenable|resume|resumes|resuming|restart|turn\s+on|add|include|append|remove|clear|drop|extend|shorten|make\s+it|keep\s+it)\b`,
		`\bset\b.*\bto\b`,
		`変更|修正|更新|調整|切り替え|切替|設定|再開|有効|オン|追加|削除|解除|変えて|直して|戻して|動かして`, // i18n-ignore: matches owner's Japanese edit verb
	}, `|`))

	recurringEditTargetRe = lazyre.New(`(?i)定时|周期|巡检|例行|scheduled\s+task|follow-?up|スケジュール|定期タスク`) // i18n-ignore: matches owner's schedule target phrasing
)

// commonRoutineNouns are short Chinese routine labels that may match when both
// the target task's title and the owner's current-turn message include the same
// noun (for example, target title "每日早报" and owner message "把早报改成 8:30").
var commonRoutineNouns = []string{
	"早报", // i18n-ignore: matches owner's Chinese routine noun
	"晚报", // i18n-ignore: matches owner's Chinese routine noun
	"日报", // i18n-ignore: matches owner's Chinese routine noun
	"周报", // i18n-ignore: matches owner's Chinese routine noun
	"月报", // i18n-ignore: matches owner's Chinese routine noun
	"简报", // i18n-ignore: matches owner's Chinese routine noun
	"巡检", // i18n-ignore: matches owner's Chinese routine noun
}

// RecurringCreate reports whether vouched owner turn text asks for something that repeats.
func RecurringCreate(text, cronExpr string) bool {
	if recurringCreateRe.MatchString(text) {
		return true
	}
	if cronExpr = strings.TrimSpace(cronExpr); cronExpr != "" && strings.Contains(strings.ToLower(text), strings.ToLower(cronExpr)) {
		return true
	}
	return false
}

// RecurringEdit reports whether vouched owner turn text asks to change the scheduled task it names.
func RecurringEdit(text, targetID, targetTitle, cronExpr string) bool {
	if !recurringEditActionRe.MatchString(text) {
		return false
	}
	if RecurringCreate(text, cronExpr) || recurringEditTargetRe.MatchString(text) {
		return true
	}
	lowerText := strings.ToLower(text)
	if id := strings.TrimSpace(targetID); id != "" && strings.Contains(lowerText, strings.ToLower(id)) {
		return true
	}
	if title := strings.TrimSpace(targetTitle); title != "" {
		lowerTitle := strings.ToLower(title)
		minRunes := 3
		if len(title) > utf8.RuneCountInString(title) { // contains non-ASCII (e.g. CJK)
			minRunes = 2
		}
		if utf8.RuneCountInString(title) >= minRunes && strings.Contains(lowerText, lowerTitle) {
			return true
		}
		for _, noun := range commonRoutineNouns {
			if strings.Contains(title, noun) && strings.Contains(text, noun) {
				return true
			}
		}
	}
	return false
}
