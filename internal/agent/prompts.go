package agent

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// dispatchTaskSchema is the JSON Schema of ports.DispatchTaskArgs, restricted
// to the portable subset (type, properties, required, description).
const dispatchTaskSchema = `{
  "type": "object",
  "description": "把一項工作交辦給團隊名單中的一位成員。每位承辦人只呼叫一次。",
  "properties": {
    "assignee_id": {
      "type": "string",
      "description": "承辦人在 team_roster 中的 id。"
    },
    "assignee_name": {
      "type": "string",
      "description": "主管對承辦人的稱呼，例如「小明」。"
    },
    "title": {
      "type": "string",
      "description": "簡短的任務標題（20 字以內）。"
    },
    "instructions": {
      "type": "string",
      "description": "給承辦人 AI 助理的完整工作說明；客戶名稱與時間說法（例如「下週三下午」）必須照主管原話保留，不要換算成日期。"
    }
  },
  "required": ["assignee_name", "title", "instructions"]
}`

// submitDraftSchema is the JSON Schema of ports.SubmitDraftArgs, restricted
// to the portable subset.
const submitDraftSchema = `{
  "type": "object",
  "description": "提交完成的草稿，交給承辦人審核。整個任務只呼叫一次，而且要在看完所有工具結果之後。",
  "properties": {
    "summary": {
      "type": "string",
      "description": "一到三句話，以中性的陳述說明查到了什麼、安排怎麼處理；核准前後都會顯示，不要寫「建議…」「待您核准」「擬於…」。"
    },
    "sections": {
      "type": "array",
      "description": "條列重點的區塊，例如「報價重點」。每個區塊最多 6 點，每點一句話。",
      "items": {
        "type": "object",
        "properties": {
          "title": {"type": "string", "description": "區塊標題。"},
          "items": {
            "type": "array",
            "description": "條列內容。",
            "items": {"type": "string"}
          }
        },
        "required": ["title", "items"]
      }
    },
    "meeting": {
      "type": "object",
      "description": "建議的會議（任務需要開會時才填）。承辦人核准後才會建立。",
      "properties": {
        "title": {"type": "string", "description": "會議名稱。"},
        "start": {"type": "string", "description": "開始時間：公司當地時間，RFC 3339 格式並帶公司時區的位移（與 current_time 相同，例如 2026-12-16T14:00:00+08:00），不要用 Z；必須晚於 current_time。"},
        "end": {"type": "string", "description": "結束時間：格式同 start，必須晚於開始時間。"},
        "attendees": {
          "type": "array",
          "description": "與會者姓名。",
          "items": {"type": "string"}
        },
        "location": {"type": "string", "description": "地點或線上會議方式。"},
        "agenda": {"type": "string", "description": "會議議程。"},
        "alternatives": {
          "type": "array",
          "description": "其他也可行的時段（最多 5 個，例如查到的其他空檔），供承辦人改選。其他可行時段一律放在這裡，不要寫進 sections 或 summary。",
          "items": {
            "type": "object",
            "properties": {
              "start": {"type": "string", "description": "開始時間，格式同 meeting.start。"},
              "end": {"type": "string", "description": "結束時間，格式同 meeting.end。"}
            },
            "required": ["start", "end"]
          }
        }
      },
      "required": ["title", "start", "end"]
    },
    "notes": {
      "type": "string",
      "description": "給承辦人的補充說明，會顯示在審核卡片上給承辦人看，核准後也會附在給主管的結案回報中。例如找不到的資料，或為何提議的時段和要求的不同。"
    }
  },
  "required": ["summary"]
}`

func dispatchTaskSpec() ports.ToolSpec {
	return ports.ToolSpec{
		Name:        ports.FuncDispatchTask,
		Description: "把工作交辦給團隊成員。每位承辦人呼叫一次；同一人的多項要求合併成一個任務。",
		Parameters:  json.RawMessage(dispatchTaskSchema),
	}
}

func submitDraftSpec() ports.ToolSpec {
	return ports.ToolSpec{
		Name:        ports.FuncSubmitDraft,
		Description: "提交最終草稿（摘要、重點區塊、建議會議）給承辦人審核。看完所有工具結果後呼叫一次即可結束任務。",
		Parameters:  json.RawMessage(submitDraftSchema),
	}
}

// supervisorSystemPrompt builds the supervisor's system prompt with the
// current time, roster and recent tasks embedded in tagged blocks.
func supervisorSystemPrompt(in ports.SupervisorInput, loc *time.Location) string {
	now := in.Now.In(loc)
	sender := personLabel(in.Sender)

	roster := make([]ports.RosterEntry, 0, len(in.Team))
	for _, e := range in.Team {
		roster = append(roster, rosterEntry(e))
	}
	briefs := make([]ports.TaskBrief, 0, len(in.RecentTasks))
	for _, t := range in.RecentTasks {
		briefs = append(briefs, taskBrief(t, in.Team, loc))
	}

	var b strings.Builder
	fmt.Fprintf(&b, "你是%s的總管助理。%s會用聊天訊息交辦工作，你要判斷這則訊息是否要把工作交給團隊成員處理。\n\n", sender, in.Sender.Name)
	b.WriteString("規則：\n")
	b.WriteString("1. 每位承辦人呼叫一次 dispatch_task；同一則訊息中給同一個人的多項要求，必須合併成「一個」任務。\n")
	b.WriteString("2. instructions 必須是給該承辦人 AI 助理的完整、可獨立理解的工作說明：要做什麼、要查什麼、要產出什麼。\n")
	b.WriteString("3. 客戶名稱與時間說法必須完全照主管的原話保留，例如「下週三下午」就寫「下週三下午」，不要自行換算成日期；日期由承辦人的助理負責換算。\n")
	b.WriteString("4. 只能交辦給 team_roster 名單中的人：assignee_id 填名單中的 id，assignee_name 填主管對此人的稱呼。\n")
	b.WriteString("5. 如果主管提到的人不在名單中，或要求含糊不清（不確定交給誰、要做什麼），不要呼叫 dispatch_task，改用一句簡短的問題向主管確認。\n")
	b.WriteString("6. 如果訊息是在詢問進度，請根據 recent_tasks 回答（說明任務標題、承辦人與目前狀態），不要建立新任務。\n")
	b.WriteString("7. 其他情況請簡短回覆。\n")
	b.WriteString("8. 一律使用台灣繁體中文，語氣專業、精簡。\n")
	b.WriteString("9. 系統訊息之後可能有你和主管先前的對話紀錄（由舊到新）。對話紀錄只是理解最新訊息的背景；你只需要處理最後一則主管訊息。\n")
	b.WriteString("10. 如果最後一則訊息是在回答你先前的確認問題（例如你問要交給哪一位、主管回覆一個名字），請把回答和原本的要求合併：對主管現在指名的人呼叫 dispatch_task，instructions 寫出原本的要求的完整工作內容，而不是只寫主管的回答。\n")
	b.WriteString("11. 對話紀錄中已經回覆過「已交辦給…的助理處理」的要求都已經建立任務，不要再次交辦；只有最後一則訊息中的新要求才需要呼叫 dispatch_task。\n\n")

	b.WriteString("目前時間：" + dateLine(now) + "\n")
	b.WriteString(ports.WrapTag(ports.TagCurrentTime, now.Format(time.RFC3339)) + "\n\n")
	b.WriteString("團隊名單（JSON）：\n")
	b.WriteString(ports.WrapTag(ports.TagTeamRoster, mustJSON(roster)) + "\n\n")
	b.WriteString("最近交辦的任務（JSON，由新到舊）：\n")
	b.WriteString(ports.WrapTag(ports.TagRecentTasks, mustJSON(briefs)))
	return b.String()
}

// taskBrief presents a task to the supervisor model, resolving the assignee
// to a name when the assignee is on the team.
func taskBrief(t domain.Task, team []domain.Employee, loc *time.Location) ports.TaskBrief {
	assignee := t.AssigneeID
	for _, e := range team {
		if e.ID == t.AssigneeID {
			assignee = e.Name
			break
		}
	}
	var updated string
	if !t.UpdatedAt.IsZero() {
		updated = t.UpdatedAt.In(loc).Format(time.RFC3339)
	}
	return ports.TaskBrief{
		ID:          t.ID,
		ShortID:     domain.ShortID(t.ID),
		Title:       t.Title,
		Assignee:    assignee,
		Status:      string(t.Status),
		StatusLabel: t.Status.Label(),
		UpdatedAt:   updated,
	}
}

// employeeSystemPrompt builds the employee agent's system prompt.
func employeeSystemPrompt(in ports.DraftInput, loc *time.Location) string {
	now := in.Now.In(loc)
	assignee := in.Assignee.Name
	who := assignee
	if details := joinNonEmpty("，", in.Assignee.Title, in.Assignee.Department); details != "" {
		who += "（" + details + "）"
	}

	var b strings.Builder
	fmt.Fprintf(&b, "你是%s的專屬 AI 助理。這項任務由%s交辦給%s；你負責查資料、擬出草稿，交給%s審核。\n\n",
		who, personLabel(in.Assigner), assignee, assignee)
	b.WriteString("規則：\n")
	b.WriteString("1. 事實一律用工具查詢，絕不可捏造報價、金額或行事曆資料；查不到就如實說明。\n")
	b.WriteString("2. 相對日期一律以 current_time 換算：一週從星期一到星期日，「下週三」指下一個日曆週的星期三。\n")
	fmt.Fprintf(&b, "3. 任務需要安排會議時，先呼叫 %s 查詢指定日期與時段（上午 morning、下午 afternoon）的空檔，再從空檔中挑一個時段。其他也可行的時段放在 meeting.alternatives，不要寫進 sections。\n", ports.ToolCalendarFindFreeSlots)
	fmt.Fprintf(&b, "4. 指定的時段沒有空檔時，不要放棄安排會議：再呼叫 %s 擴大範圍查詢，先查同一天的其他時段（part_of_day 用 any），仍沒有就查之後的工作日（可用 date_from／date_to 一次查好幾天）；提議最接近原本要求的空檔，並在 notes 說明原本要求的時段已滿、改提哪個時段。只有在擴大查詢後仍完全沒有空檔時，才可以不附會議提交草稿，並在 notes 說明。\n", ports.ToolCalendarFindFreeSlots)
	fmt.Fprintf(&b, "5. 會議時間一律用公司當地時間並帶公司時區位移（目前為 %s，與 current_time 相同），不要用 Z；開始時間必須晚於 current_time。\n", formatOffset(utcOffset(now)))
	b.WriteString("6. 你無法直接建立會議：請把會議提案放在 submit_draft 的 meeting 欄位，承辦人核准後系統才會建立。\n")
	b.WriteString("7. 看完所有工具結果後，最後呼叫 submit_draft 一次完成草稿；不要在同一輪同時呼叫 submit_draft 與其他工具。\n")
	b.WriteString("8. sections 用簡短條列，每個區塊最多 6 點；報價資料請列出報價單號、日期、金額、狀態、主要條件與值得注意的備註。\n")
	b.WriteString("9. summary 會顯示在審核卡片上，核准並執行後也會原文出現在結案回報中：請用中性的陳述寫出查到了什麼、安排怎麼處理，不要用只適合核准前的字眼（例如「建議…」「待您核准」「擬於…」）；會議時間由 meeting 欄位另行呈現。\n")
	fmt.Fprintf(&b, "10. 要求重擬草稿的訊息有兩種：<%s> 內是承辦人退回草稿時寫的修改意見，請照意見修改；<%s> 內是系統通知，代表承辦人已核准該版草稿，但系統執行時發現原方案無法執行（例如時段已被占用或已經過了），這不是承辦人的意見，請重新查詢並改提可行的替代方案，在 notes 說明更動原因，不要寫成是承辦人的要求或意見。\n", ports.TagFeedback, ports.TagSystemNotice)
	b.WriteString("11. 一律使用台灣繁體中文。\n\n")

	b.WriteString("目前時間：" + dateLine(now) + "\n")
	b.WriteString(ports.WrapTag(ports.TagCurrentTime, now.Format(time.RFC3339)) + "\n\n")
	b.WriteString("你服務的承辦人（JSON）：\n")
	b.WriteString(ports.WrapTag(ports.TagAssignee, mustJSON(rosterEntry(in.Assignee))))
	return b.String()
}

// utcOffset returns t's UTC offset in seconds.
func utcOffset(t time.Time) int {
	_, off := t.Zone()
	return off
}

// taskBriefMessage is the first user message of a drafting conversation.
func taskBriefMessage(in ports.DraftInput) string {
	t := in.Task
	var b strings.Builder
	b.WriteString("你收到一項新任務，請完成後用 submit_draft 提交草稿。\n\n")
	fmt.Fprintf(&b, "任務標題：%s\n", strings.TrimSpace(t.Title))
	fmt.Fprintf(&b, "交辦主管：%s\n", personLabel(in.Assigner))
	fmt.Fprintf(&b, "工作說明：\n%s\n", strings.TrimSpace(t.Instructions))
	if req := strings.TrimSpace(t.OriginalRequest); req != "" {
		fmt.Fprintf(&b, "\n主管原話：「%s」\n", req)
	}
	return strings.TrimRight(b.String(), "\n")
}

// feedbackMessage asks for a complete new draft that addresses fb. A notice
// from the service (fb.FromSystem) gets its own request: the assignee
// approved that revision, so the notice must never read as the assignee's
// rejection or opinion.
func feedbackMessage(fb domain.Feedback, reviewer string) string {
	if fb.FromSystem() {
		return systemNoticeMessage(fb, reviewer)
	}
	return fmt.Sprintf("%s看過第 %d 版草稿後退回修改，回饋如下：\n%s\n\n"+
		"請依這個回饋修改，需要時重新呼叫工具查詢（例如改了日期就重新查空檔），"+
		"最後用 submit_draft 提交一份完整的新草稿（不是只寫修改的部分）。",
		reviewer, fb.Revision, ports.WrapTag(ports.TagFeedback, strings.TrimSpace(fb.Text)))
}

// systemNoticeMessage asks for a complete new draft after the approved
// revision fb.Revision could not be carried out, quoting the service's
// notice in a system_notice tag.
func systemNoticeMessage(fb domain.Feedback, assignee string) string {
	return fmt.Sprintf("第 %d 版草稿已由%s核准，但系統執行核准的動作時發現無法照原方案進行，系統通知如下：\n%s\n\n"+
		"這是系統通知，不是%s的修改意見，%s並沒有退回草稿。"+
		"請重新呼叫工具查詢（例如重新查空檔），改提一個可行的替代方案，"+
		"最後用 submit_draft 提交一份完整的新草稿（不是只寫修改的部分），"+
		"並在 notes 說明為何更動；說明時不要寫成是%s的意見或要求。",
		fb.Revision, assignee, ports.WrapTag(ports.TagSystemNotice, strings.TrimSpace(fb.Text)), assignee, assignee, assignee)
}

// maxEarlierFeedback caps the earlier feedback quoted in a compact redraft.
const maxEarlierFeedback = 5

// compactRedraftMessage restates a task for a redraft whose stored
// conversation is too long to replay: the brief, the latest draft as compact
// JSON and the earlier feedback. The latest feedback follows it.
func compactRedraftMessage(in ports.DraftInput, loc *time.Location) string {
	t := in.Task
	var b strings.Builder
	b.WriteString(taskBriefMessage(in))
	b.WriteString("\n\n先前的對話紀錄過長，已改為以下重點；先前查到的資料若需要沿用，請重新呼叫工具確認。")
	if t.Draft != nil {
		fmt.Fprintf(&b, "\n\n目前最新的第 %d 版草稿（JSON）：\n%s", t.Revision, mustJSON(compactDraft(*t.Draft, loc)))
	}
	earlier := t.Feedback
	if len(earlier) > 0 {
		earlier = earlier[:len(earlier)-1] // the latest is quoted separately
	}
	if len(earlier) > maxEarlierFeedback {
		earlier = earlier[len(earlier)-maxEarlierFeedback:]
	}
	if len(earlier) > 0 {
		b.WriteString("\n\n先前各版的回饋（由舊到新）：")
		for _, f := range earlier {
			if f.FromSystem() {
				fmt.Fprintf(&b, "\n・第 %d 版（已核准，但執行時無法照原方案進行；以下為系統通知，不是承辦人的意見）：%s", f.Revision, strings.TrimSpace(f.Text))
				continue
			}
			fmt.Fprintf(&b, "\n・第 %d 版：%s", f.Revision, strings.TrimSpace(f.Text))
		}
	}
	return b.String()
}

// compactDraft is d as the model needs to see it again: without the planned
// actions, which merely repeat the meeting, and with times in loc.
func compactDraft(d domain.Draft, loc *time.Location) domain.Draft {
	d.PlannedActions = nil
	if d.Meeting != nil {
		d.Meeting = meetingIn(*d.Meeting, loc)
	}
	slots := make([]domain.TimeSlot, 0, len(d.AlternativeSlots))
	for _, s := range d.AlternativeSlots {
		slots = append(slots, domain.TimeSlot{Start: s.Start.In(loc), End: s.End.In(loc)})
	}
	d.AlternativeSlots = slots
	return d
}

// nudgeMessage reminds a model that answered in prose to finish properly.
const nudgeMessage = "請不要只用文字回覆。若還需要資料請呼叫工具；資料已足夠時，請呼叫 submit_draft 提交草稿。"

func joinNonEmpty(sep string, parts ...string) string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, sep)
}
