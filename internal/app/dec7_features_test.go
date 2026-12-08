package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
	"time"

	"followapi/internal/attachments"
)

func TestMonitorManagesTasksInEveryProject(t *testing.T) {
	pw := "Password#1234"
	e := newTestEnv(t)

	e.seedUser("CEO", "ceo@example.com", "ceo", pw, nil, nil)
	pmID := e.seedUser("PM", "pm@example.com", "pm", pw, nil, nil)
	monID := e.seedUser("Monitor", "mon@example.com", "monitor", pw, nil, nil)
	empID := e.seedUser("Emp", "emp@example.com", "employee", pw, nil, nil)
	outsiderID := e.seedUser("Outsider", "out@example.com", "employee", pw, nil, nil)

	pmTok := e.login("pm@example.com", pw)
	monTok := e.login("mon@example.com", pw)
	empTok := e.login("emp@example.com", pw)

	code, pResp, raw := e.req("POST", "/api/v1/projects", pmTok, map[string]any{
		"name":        "Project Alpha",
		"description": "Monitor test",
		"pm_id":       pmID,
		"start":       "2026-01-01",
		"end":         "2026-12-31",
		"member_ids":  []int64{empID},
	})
	if code != 201 {
		t.Fatalf("create project failed (%d): %s", code, string(raw))
	}
	var proj map[string]any
	_ = json.Unmarshal(pResp.Data, &proj)
	pid := int64(proj["id"].(float64))

	// Monitor is NOT PM and NOT in member_ids, yet manages tasks in any project:
	// 1. POST /projects/:id/tasks (and brings outsider into project)
	code, t1Resp, raw := e.req("POST", fmt.Sprintf("/api/v1/projects/%d/tasks", pid), monTok, map[string]any{
		"title":       "Monitor Created Task",
		"priority":    "high",
		"assignee_id": outsiderID,
	})
	if code != 201 {
		t.Fatalf("monitor POST task failed (%d): %s", code, string(raw))
	}
	var t1 map[string]any
	_ = json.Unmarshal(t1Resp.Data, &t1)
	t1ID := int64(t1["id"].(float64))
	if int64(t1["created_by"].(float64)) != monID {
		t.Fatalf("expected created_by=%d, got %v", monID, t1["created_by"])
	}

	// Create second task assigned to emp for dependency & approval tests
	code, t2Resp, raw := e.req("POST", fmt.Sprintf("/api/v1/projects/%d/tasks", pid), empTok, map[string]any{
		"title":       "Emp Task",
		"priority":    "medium",
		"assignee_id": empID,
	})
	if code != 201 {
		t.Fatalf("emp POST task failed (%d): %s", code, string(raw))
	}
	var t2 map[string]any
	_ = json.Unmarshal(t2Resp.Data, &t2)
	t2ID := int64(t2["id"].(float64))

	// 2. PATCH /tasks/:id
	code, _, raw = e.req("PATCH", fmt.Sprintf("/api/v1/tasks/%d", t1ID), monTok, map[string]any{
		"title": "Monitor Edited Task",
	})
	if code != 200 {
		t.Fatalf("monitor PATCH task failed (%d): %s", code, string(raw))
	}

	// 3. PUT /tasks/:id/dependencies
	code, _, raw = e.req("PUT", fmt.Sprintf("/api/v1/tasks/%d/dependencies", t1ID), monTok, map[string]any{
		"depends_on": []int64{t2ID},
	})
	if code != 200 {
		t.Fatalf("monitor PUT dependencies failed (%d): %s", code, string(raw))
	}

	// Employee requests approval on t2 -> Monitor approves via POST /tasks/:id/approval
	code, moveResp, raw := e.req("POST", fmt.Sprintf("/api/v1/tasks/%d/status", t2ID), empTok, map[string]any{
		"status": "completed",
	})
	if code != 200 {
		t.Fatalf("emp move to completed failed (%d): %s", code, string(raw))
	}
	var mv map[string]any
	_ = json.Unmarshal(moveResp.Data, &mv)
	if mv["outcome"] != "approval_requested" {
		t.Fatalf("expected approval_requested, got %v", mv["outcome"])
	}

	// 4. POST /tasks/:id/approval
	code, appResp, raw := e.req("POST", fmt.Sprintf("/api/v1/tasks/%d/approval", t2ID), monTok, map[string]any{
		"approve": true,
	})
	if code != 200 {
		t.Fatalf("monitor POST approval failed (%d): %s", code, string(raw))
	}
	var t2App map[string]any
	_ = json.Unmarshal(appResp.Data, &t2App)
	if t2App["status"] != "completed" {
		t.Fatalf("expected t2 status=completed after monitor approval, got %v", t2App["status"])
	}

	// 5. POST /tasks/:id/status (monitor moves directly to completed without approval request)
	code, monMoveResp, raw := e.req("POST", fmt.Sprintf("/api/v1/tasks/%d/status", t1ID), monTok, map[string]any{
		"status": "completed",
	})
	if code != 200 {
		t.Fatalf("monitor POST status failed (%d): %s", code, string(raw))
	}
	var mmv map[string]any
	_ = json.Unmarshal(monMoveResp.Data, &mmv)
	if mmv["outcome"] != "moved" {
		t.Fatalf("expected outcome=moved for monitor, got %v", mmv["outcome"])
	}
	if mmv["task"].(map[string]any)["status"] != "completed" {
		t.Fatalf("expected t1 completed, got %v", mmv["task"])
	}
}

func TestTaskParticipantsHelperIDs(t *testing.T) {
	pw := "Password#1234"
	e := newTestEnv(t)

	e.seedUser("CEO", "ceo@example.com", "ceo", pw, nil, nil)
	pmID := e.seedUser("PM", "pm@example.com", "pm", pw, nil, nil)
	adminID := e.seedUser("Admin", "admin@example.com", "admin", pw, nil, nil)
	saraID := e.seedUser("Sara", "sara@example.com", "employee", pw, nil, nil)
	aliID := e.seedUser("Ali", "ali@example.com", "employee", pw, nil, nil)
	zainabID := e.seedUser("Zainab", "zainab@example.com", "employee", pw, nil, nil)
	outsiderID := e.seedUser("Outsider", "out@example.com", "employee", pw, nil, nil)
	inactiveID := e.seedUser("Inactive", "off@example.com", "employee", pw, nil, nil)
	_, _ = e.db.Exec(`UPDATE users SET active = 0 WHERE id = ?`, inactiveID)

	var extraIDs []int64
	for i := 1; i <= 7; i++ {
		extraIDs = append(extraIDs, e.seedUser(fmt.Sprintf("Extra%d", i), fmt.Sprintf("ex%d@example.com", i), "employee", pw, nil, nil))
	}

	pmTok := e.login("pm@example.com", pw)
	aliTok := e.login("ali@example.com", pw)
	zainabTok := e.login("zainab@example.com", pw)

	code, pResp, raw := e.req("POST", "/api/v1/projects", pmTok, map[string]any{
		"name":        "Participants Project",
		"description": "Helper IDs test",
		"pm_id":       pmID,
		"start":       "2026-01-01",
		"end":         "2026-12-31",
		"member_ids":  []int64{saraID, aliID, zainabID},
	})
	if code != 201 {
		t.Fatalf("create project failed (%d): %s", code, string(raw))
	}
	var proj map[string]any
	_ = json.Unmarshal(pResp.Data, &proj)
	pid := int64(proj["id"].(float64))

	// Create task with duplicates, assignee inside helper_ids, and an outsider
	code, tResp, raw := e.req("POST", fmt.Sprintf("/api/v1/projects/%d/tasks", pid), pmTok, map[string]any{
		"title":       "Shared Task",
		"priority":    "medium",
		"assignee_id": saraID,
		"helper_ids":  []int64{aliID, aliID, saraID, outsiderID},
	})
	if code != 201 {
		t.Fatalf("create task with helpers failed (%d): %s", code, string(raw))
	}
	var task map[string]any
	_ = json.Unmarshal(tResp.Data, &task)
	tid := int64(task["id"].(float64))
	helpers := toInt64List(task["helper_ids"])
	if len(helpers) != 2 || helpers[0] != aliID || helpers[1] != outsiderID {
		t.Fatalf("expected helper_ids=[%d, %d], got %v", aliID, outsiderID, task["helper_ids"])
	}

	// Outsider joined project and got project_added + task_assigned; Ali & Sara got task_assigned
	for _, uid := range []int64{saraID, aliID, outsiderID} {
		var cnt int
		_ = e.db.QueryRow(`SELECT COUNT(*) FROM notifications WHERE user_id = ? AND kind = 'task_assigned' AND task_id = ?`, uid, tid).Scan(&cnt)
		if cnt != 1 {
			t.Fatalf("expected 1 task_assigned for user %d, got %d", uid, cnt)
		}
	}
	var projAddedCnt int
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM notifications WHERE user_id = ? AND kind = 'project_added' AND project_id = ?`, outsiderID, pid).Scan(&projAddedCnt)
	if projAddedCnt != 1 {
		t.Fatalf("expected project_added for outsider, got %d", projAddedCnt)
	}

	// /me/tasks includes the task for participant Ali
	code, myResp, _ := e.req("GET", "/api/v1/me/tasks", aliTok, nil)
	if code != 200 {
		t.Fatalf("GET /me/tasks failed: %d", code)
	}
	var myTasks []map[string]any
	_ = json.Unmarshal(myResp.Data, &myTasks)
	if len(myTasks) != 1 || int64(myTasks[0]["id"].(float64)) != tid {
		t.Fatalf("expected Ali's /me/tasks to contain task %d, got %v", tid, myTasks)
	}

	// Participant Ali can move the task; Sara & Outsider & PM get task_status
	code, mvResp, raw := e.req("POST", fmt.Sprintf("/api/v1/tasks/%d/status", tid), aliTok, map[string]any{"status": "in_review"})
	if code != 200 {
		t.Fatalf("participant move failed (%d): %s", code, string(raw))
	}
	var mv map[string]any
	_ = json.Unmarshal(mvResp.Data, &mv)
	if mv["task"].(map[string]any)["status"] != "in_review" {
		t.Fatalf("expected status=in_review, got %v", mv)
	}
	for _, uid := range []int64{saraID, outsiderID, pmID} {
		var cnt int
		_ = e.db.QueryRow(`SELECT COUNT(*) FROM notifications WHERE user_id = ? AND kind = 'task_status' AND task_id = ?`, uid, tid).Scan(&cnt)
		if cnt != 1 {
			t.Fatalf("expected task_status notification for user %d, got %d", uid, cnt)
		}
	}

	// PATCH helper_ids: [ali, zainab] -> logs helpers event and notifies ONLY zainab (newly added)
	code, upResp, raw := e.req("PATCH", fmt.Sprintf("/api/v1/tasks/%d", tid), pmTok, map[string]any{
		"helper_ids": []int64{aliID, zainabID},
	})
	if code != 200 {
		t.Fatalf("PATCH helper_ids failed (%d): %s", code, string(raw))
	}
	_ = json.Unmarshal(upResp.Data, &task)
	helpers = toInt64List(task["helper_ids"])
	if len(helpers) != 2 || helpers[0] != aliID || helpers[1] != zainabID {
		t.Fatalf("expected [%d, %d], got %v", aliID, zainabID, task["helper_ids"])
	}
	var aliAssignedCnt, zainabAssignedCnt int
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM notifications WHERE user_id = ? AND kind = 'task_assigned' AND task_id = ?`, aliID, tid).Scan(&aliAssignedCnt)
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM notifications WHERE user_id = ? AND kind = 'task_assigned' AND task_id = ?`, zainabID, tid).Scan(&zainabAssignedCnt)
	if aliAssignedCnt != 1 || zainabAssignedCnt != 1 {
		t.Fatalf("expected ali=1 (no duplicate) and zainab=1, got ali=%d zainab=%d", aliAssignedCnt, zainabAssignedCnt)
	}

	code, hResp, _ := e.req("GET", fmt.Sprintf("/api/v1/tasks/%d/history", tid), pmTok, nil)
	if code != 200 {
		t.Fatalf("GET history failed: %d", code)
	}
	var hist []map[string]any
	_ = json.Unmarshal(hResp.Data, &hist)
	last := hist[len(hist)-1]
	if last["kind"] != "helpers" || last["from"] != fmt.Sprintf("%d,%d", aliID, outsiderID) || last["to"] != fmt.Sprintf("%d,%d", aliID, zainabID) {
		t.Fatalf("unexpected helpers history event: %v", last)
	}
	histBefore := len(hist)

	// Sending same helper_ids logs nothing
	code, _, _ = e.req("PATCH", fmt.Sprintf("/api/v1/tasks/%d", tid), pmTok, map[string]any{
		"helper_ids": []int64{aliID, zainabID},
	})
	if code != 200 {
		t.Fatalf("PATCH same helper_ids failed: %d", code)
	}
	_, hResp2, _ := e.req("GET", fmt.Sprintf("/api/v1/tasks/%d/history", tid), pmTok, nil)
	var hist2 []map[string]any
	_ = json.Unmarshal(hResp2.Data, &hist2)
	if len(hist2) != histBefore {
		t.Fatalf("expected no history event on unchanged helper_ids, before=%d after=%d", histBefore, len(hist2))
	}

	// Omitting helper_ids leaves participants unchanged
	code, upTitleResp, _ := e.req("PATCH", fmt.Sprintf("/api/v1/tasks/%d", tid), pmTok, map[string]any{"title": "Shared Task v2"})
	if code != 200 {
		t.Fatalf("PATCH title failed: %d", code)
	}
	_ = json.Unmarshal(upTitleResp.Data, &task)
	if len(toInt64List(task["helper_ids"])) != 2 {
		t.Fatalf("expected helper_ids preserved on title-only PATCH, got %v", task["helper_ids"])
	}

	// Changing assignee_id to Ali removes Ali from helper_ids and logs helpers event
	code, upAssResp, raw := e.req("PATCH", fmt.Sprintf("/api/v1/tasks/%d", tid), pmTok, map[string]any{"assignee_id": aliID})
	if code != 200 {
		t.Fatalf("PATCH assignee_id failed (%d): %s", code, string(raw))
	}
	_ = json.Unmarshal(upAssResp.Data, &task)
	helpers = toInt64List(task["helper_ids"])
	if int64(task["assignee_id"].(float64)) != aliID || len(helpers) != 1 || helpers[0] != zainabID {
		t.Fatalf("expected assignee=%d helper_ids=[%d], got assignee=%v helpers=%v", aliID, zainabID, task["assignee_id"], task["helper_ids"])
	}

	// Changing due notifies both assignee (Ali) and participant (Zainab) with task_due_changed
	yesterday := time.Now().UTC().AddDate(0, 0, -1).Format("2006-01-02")
	code, _, raw = e.req("PATCH", fmt.Sprintf("/api/v1/tasks/%d", tid), pmTok, map[string]any{"due": yesterday})
	if code != 200 {
		t.Fatalf("PATCH due failed (%d): %s", code, string(raw))
	}
	for _, uid := range []int64{aliID, zainabID} {
		var cnt int
		_ = e.db.QueryRow(`SELECT COUNT(*) FROM notifications WHERE user_id = ? AND kind = 'task_due_changed' AND task_id = ?`, uid, tid).Scan(&cnt)
		if cnt != 1 {
			t.Fatalf("expected task_due_changed for %d, got %d", uid, cnt)
		}
	}

	// Reminders notify both assignee and participants for overdue tasks
	if _, rerr := e.app.Reminders.Send(context.Background(), ""); rerr != nil {
		t.Fatalf("Reminders.Send failed: %v", rerr)
	}
	var zainabOverdue int
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM notifications WHERE user_id = ? AND kind = 'task_overdue' AND task_id = ?`, zainabID, tid).Scan(&zainabOverdue)
	if zainabOverdue != 1 {
		t.Fatalf("expected task_overdue for participant %d, got %d", zainabID, zainabOverdue)
	}

	// Reports still count assignee only (Ali has 1 open task, Zainab has 0)
	code, repResp, _ := e.req("GET", "/api/v1/reports/overview", pmTok, nil)
	if code != 200 {
		t.Fatalf("GET /reports/overview failed: %d", code)
	}
	var ov map[string]any
	_ = json.Unmarshal(repResp.Data, &ov)
	for _, pr := range ov["people"].([]any) {
		row := pr.(map[string]any)
		if int64(row["user_id"].(float64)) == zainabID && int(row["open"].(float64)) > 0 {
			t.Fatalf("expected reports to count assignee only, not participant Zainab: %v", row)
		}
	}

	// Validation: admin, inactive, > 8 helpers, non-array -> 422 on helper_ids
	nineIDs := append([]int64{saraID, zainabID}, extraIDs...)
	for _, bad := range []any{
		[]int64{adminID},
		[]int64{inactiveID},
		nineIDs,
		"not-an-array",
	} {
		code, errResp, _ := e.req("PATCH", fmt.Sprintf("/api/v1/tasks/%d", tid), pmTok, map[string]any{"helper_ids": bad})
		if code != 422 || errResp.Errors["helper_ids"] == nil {
			t.Fatalf("expected 422 on helper_ids for %v, got code=%d errs=%v", bad, code, errResp.Errors)
		}
	}

	// Dependency done notifies participant even when waiting task has no assignee_id (only helper_ids)
	code, wResp, raw := e.req("POST", fmt.Sprintf("/api/v1/projects/%d/tasks", pid), pmTok, map[string]any{
		"title":      "Helper-only Waiter",
		"priority":   "low",
		"helper_ids": []int64{zainabID},
	})
	if code != 201 {
		t.Fatalf("create waiter failed (%d): %s", code, string(raw))
	}
	var wTask map[string]any
	_ = json.Unmarshal(wResp.Data, &wTask)
	wID := int64(wTask["id"].(float64))
	code, _, _ = e.req("PUT", fmt.Sprintf("/api/v1/tasks/%d/dependencies", wID), pmTok, map[string]any{"depends_on": []int64{tid}})
	if code != 200 {
		t.Fatalf("set dependencies failed: %d", code)
	}
	code, _, raw = e.req("POST", fmt.Sprintf("/api/v1/tasks/%d/status", tid), pmTok, map[string]any{"status": "completed"})
	if code != 200 {
		t.Fatalf("complete blocker failed (%d): %s", code, string(raw))
	}
	var depDoneCnt int
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM notifications WHERE user_id = ? AND kind = 'dependency_done' AND task_id = ?`, zainabID, wID).Scan(&depDoneCnt)
	if depDoneCnt != 1 {
		t.Fatalf("expected dependency_done for helper-only task participant, got %d", depDoneCnt)
	}

	// Clearing helper_ids with [] omits field and logs helpers event with no `to`
	code, clrResp, _ := e.req("PATCH", fmt.Sprintf("/api/v1/tasks/%d", tid), pmTok, map[string]any{"helper_ids": []int64{}})
	if code != 200 {
		t.Fatalf("clear helper_ids failed: %d", code)
	}
	var clrTask map[string]any
	_ = json.Unmarshal(clrResp.Data, &clrTask)
	if _, has := clrTask["helper_ids"]; has {
		t.Fatalf("expected helper_ids omitted when cleared, got %v", clrTask["helper_ids"])
	}
	// Zainab shouldn't be able to move anymore
	code, _, _ = e.req("POST", fmt.Sprintf("/api/v1/tasks/%d/status", tid), zainabTok, map[string]any{"status": "todo"})
	if code != 403 {
		t.Fatalf("expected 403 for removed helper moving task, got %d", code)
	}
}

func TestMemberAddTasks(t *testing.T) {
	pw := "Password#1234"
	e := newTestEnv(t)

	pmID := e.seedUser("PM", "pm@example.com", "pm", pw, nil, nil)
	saraID := e.seedUser("Sara", "sara@example.com", "employee", pw, nil, nil)
	aliID := e.seedUser("Ali", "ali@example.com", "employee", pw, nil, nil)
	zainabID := e.seedUser("Zainab", "zainab@example.com", "employee", pw, nil, nil)
	outsiderID := e.seedUser("Outsider", "out@example.com", "employee", pw, nil, nil)
	adminID := e.seedUser("Admin", "admin@example.com", "admin", pw, nil, nil)

	pmTok := e.login("pm@example.com", pw)
	saraTok := e.login("sara@example.com", pw)
	adminTok := e.login("admin@example.com", pw)

	code, p1Resp, _ := e.req("POST", "/api/v1/projects", pmTok, map[string]any{
		"name": "Proj 1", "description": "d", "pm_id": pmID, "start": "2026-01-01", "end": "2026-12-31",
		"member_ids": []int64{saraID, aliID, zainabID},
	})
	if code != 201 {
		t.Fatalf("create p1 failed: %d", code)
	}
	var p1 map[string]any
	_ = json.Unmarshal(p1Resp.Data, &p1)
	p1ID := int64(p1["id"].(float64))

	code, p2Resp, _ := e.req("POST", "/api/v1/projects", pmTok, map[string]any{
		"name": "Proj 2", "description": "d", "pm_id": pmID, "start": "2026-01-01", "end": "2026-12-31",
		"member_ids": []int64{aliID},
	})
	if code != 201 {
		t.Fatalf("create p2 failed: %d", code)
	}
	var p2 map[string]any
	_ = json.Unmarshal(p2Resp.Data, &p2)
	p2ID := int64(p2["id"].(float64))

	// Sara (member) creates a task for Ali & Zainab (members) -> 201
	code, tResp, raw := e.req("POST", fmt.Sprintf("/api/v1/projects/%d/tasks", p1ID), saraTok, map[string]any{
		"title":       "Member Created",
		"priority":    "medium",
		"assignee_id": aliID,
		"helper_ids":  []int64{zainabID},
	})
	if code != 201 {
		t.Fatalf("member add task failed (%d): %s", code, string(raw))
	}
	var task map[string]any
	_ = json.Unmarshal(tResp.Data, &task)
	tid := int64(task["id"].(float64))
	if int64(task["created_by"].(float64)) != saraID {
		t.Fatalf("expected created_by=%d, got %v", saraID, task["created_by"])
	}

	// Outsider as assignee -> 422 on assignee_id; nobody joins project
	code, errA, _ := e.req("POST", fmt.Sprintf("/api/v1/projects/%d/tasks", p1ID), saraTok, map[string]any{
		"title": "Bad Assignee", "priority": "low", "assignee_id": outsiderID,
	})
	if code != 422 || errA.Errors["assignee_id"] == nil {
		t.Fatalf("expected 422 on assignee_id for outsider, got code=%d errs=%v", code, errA.Errors)
	}

	// Outsider in helper_ids -> 422 on helper_ids; nobody joins project
	code, errH, _ := e.req("POST", fmt.Sprintf("/api/v1/projects/%d/tasks", p1ID), saraTok, map[string]any{
		"title": "Bad Helper", "priority": "low", "assignee_id": aliID, "helper_ids": []int64{outsiderID},
	})
	if code != 422 || errH.Errors["helper_ids"] == nil {
		t.Fatalf("expected 422 on helper_ids for outsider, got code=%d errs=%v", code, errH.Errors)
	}

	var outsiderMemCnt int
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM project_members WHERE project_id = ? AND user_id = ?`, p1ID, outsiderID).Scan(&outsiderMemCnt)
	if outsiderMemCnt != 0 {
		t.Fatalf("outsider must not join project via employee task creation")
	}

	// Non-member Sara on Proj 2 -> 404; Admin on Proj 1 -> 403
	code, _, _ = e.req("POST", fmt.Sprintf("/api/v1/projects/%d/tasks", p2ID), saraTok, map[string]any{"title": "x", "priority": "low"})
	if code != 404 {
		t.Fatalf("expected 404 for non-member adding task, got %d", code)
	}
	code, _, _ = e.req("POST", fmt.Sprintf("/api/v1/projects/%d/tasks", p1ID), adminTok, map[string]any{"title": "x", "priority": "low"})
	if code != 403 {
		t.Fatalf("expected 403 for admin adding task, got %d", code)
	}
	_ = adminID

	// Editing and dependencies remain managers-only -> 403 for Sara
	code, _, _ = e.req("PATCH", fmt.Sprintf("/api/v1/tasks/%d", tid), saraTok, map[string]any{"title": "Hack"})
	if code != 403 {
		t.Fatalf("expected 403 for employee editing task, got %d", code)
	}
	code, _, _ = e.req("PUT", fmt.Sprintf("/api/v1/tasks/%d/dependencies", tid), saraTok, map[string]any{"depends_on": []int64{}})
	if code != 403 {
		t.Fatalf("expected 403 for employee setting dependencies, got %d", code)
	}
}

func TestMonitorRemoveUsersAndRenameTeams(t *testing.T) {
	pw := "Password#1234"
	e := newTestEnv(t)

	ceoID := e.seedUser("CEO", "ceo@example.com", "ceo", pw, nil, nil)
	adminID := e.seedUser("Admin", "admin@example.com", "admin", pw, nil, nil)
	monID := e.seedUser("Monitor", "mon@example.com", "monitor", pw, nil, nil)
	pmID := e.seedUser("PM", "pm@example.com", "pm", pw, nil, nil)
	leadID := e.seedUser("Lead", "lead@example.com", "lead", pw, nil, nil)
	empID := e.seedUser("Emp", "emp@example.com", "employee", pw, nil, nil)

	team1ID := e.seedTeam("فريق أول", &leadID)
	team2ID := e.seedTeam("فريق ثانٍ", nil)
	_ = team2ID

	monTok := e.login("mon@example.com", pw)
	pmTok := e.login("pm@example.com", pw)
	leadTok := e.login("lead@example.com", pw)
	empTok := e.login("emp@example.com", pw)

	// Monitor stops employee -> 200, audit user_stopped, session ended, login 403
	code, uResp, raw := e.req("PATCH", fmt.Sprintf("/api/v1/admin/users/%d", empID), monTok, map[string]any{"active": false})
	if code != 200 {
		t.Fatalf("monitor stop employee failed (%d): %s", code, string(raw))
	}
	var stoppedUser map[string]any
	_ = json.Unmarshal(uResp.Data, &stoppedUser)
	if stoppedUser["active"] != false {
		t.Fatalf("expected active=false, got %v", stoppedUser["active"])
	}
	var action string
	var actorID int64
	_ = e.db.QueryRow(`SELECT action, actor_id FROM audit_logs WHERE target_type='user' AND target_id=? ORDER BY id DESC LIMIT 1`, empID).Scan(&action, &actorID)
	if action != "user_stopped" || actorID != monID {
		t.Fatalf("expected user_stopped by monitor %d, got action=%s actor=%d", monID, action, actorID)
	}
	// Old token is invalidated -> 401
	code, _, _ = e.req("GET", "/api/v1/me", empTok, nil)
	if code != 401 {
		t.Fatalf("expected 401 for stopped user token, got %d", code)
	}
	// Login refused -> 403
	code, _, _ = e.req("POST", "/api/v1/auth/login", "", map[string]any{"identifier": "emp@example.com", "password": pw})
	if code != 403 {
		t.Fatalf("expected 403 for stopped user login, got %d", code)
	}

	// Monitor restarts employee -> 200, audit user_restarted, can log in again
	code, _, raw = e.req("PATCH", fmt.Sprintf("/api/v1/admin/users/%d", empID), monTok, map[string]any{"active": true})
	if code != 200 {
		t.Fatalf("monitor restart employee failed (%d): %s", code, string(raw))
	}
	_ = e.db.QueryRow(`SELECT action, actor_id FROM audit_logs WHERE target_type='user' AND target_id=? ORDER BY id DESC LIMIT 1`, empID).Scan(&action, &actorID)
	if action != "user_restarted" || actorID != monID {
		t.Fatalf("expected user_restarted by monitor %d, got action=%s actor=%d", monID, action, actorID)
	}
	_ = e.login("emp@example.com", pw)

	// Monitor cannot touch CEO or Admin (403), nor herself (409)
	for _, targetID := range []int64{ceoID, adminID} {
		code, _, _ = e.req("PATCH", fmt.Sprintf("/api/v1/admin/users/%d", targetID), monTok, map[string]any{"active": false})
		if code != 403 {
			t.Fatalf("expected 403 when monitor stops %d, got %d", targetID, code)
		}
	}
	code, _, _ = e.req("PATCH", fmt.Sprintf("/api/v1/admin/users/%d", monID), monTok, map[string]any{"active": false})
	if code != 409 {
		t.Fatalf("expected 409 when monitor stops herself, got %d", code)
	}

	// Any other key -> 403
	for _, badBody := range []map[string]any{
		{"title": "x"},
		{"active": false, "role": "lead"},
		{"unlock": true},
		{},
		{"active": "false"},
	} {
		code, _, _ = e.req("PATCH", fmt.Sprintf("/api/v1/admin/users/%d", empID), monTok, badBody)
		if code != 403 {
			t.Fatalf("expected 403 for monitor PATCH user with %v, got %d", badBody, code)
		}
	}

	// PM running unfinished project -> 409
	code, _, _ = e.req("POST", "/api/v1/projects", pmTok, map[string]any{
		"name": "Open Proj", "description": "d", "pm_id": pmID, "start": "2026-01-01", "end": "2026-12-31",
	})
	if code != 201 {
		t.Fatalf("create project failed: %d", code)
	}
	code, _, _ = e.req("PATCH", fmt.Sprintf("/api/v1/admin/users/%d", pmID), monTok, map[string]any{"active": false})
	if code != 409 {
		t.Fatalf("expected 409 stopping PM with open project, got %d", code)
	}

	// Lead cannot stop users -> 403
	code, _, _ = e.req("PATCH", fmt.Sprintf("/api/v1/admin/users/%d", empID), leadTok, map[string]any{"active": false})
	if code != 403 {
		t.Fatalf("expected 403 for lead stopping user, got %d", code)
	}

	// Monitor renames team: keeps lead_id, logs team_changed with changes
	code, tmResp, raw := e.req("PATCH", fmt.Sprintf("/api/v1/admin/teams/%d", team1ID), monTok, map[string]any{
		"name":    "  فريق المنصة ",
		"name_en": "Platform team",
	})
	if code != 200 {
		t.Fatalf("monitor rename team failed (%d): %s", code, string(raw))
	}
	var tm map[string]any
	_ = json.Unmarshal(tmResp.Data, &tm)
	if tm["name"] != "فريق المنصة" || tm["name_en"] != "Platform team" || int64(tm["lead_id"].(float64)) != leadID {
		t.Fatalf("unexpected renamed team: %v", tm)
	}
	var changesJSON string
	_ = e.db.QueryRow(`SELECT action, actor_id, changes FROM audit_logs WHERE target_type='team' AND target_id=? ORDER BY id DESC LIMIT 1`, team1ID).Scan(&action, &actorID, &changesJSON)
	if action != "team_changed" || actorID != monID || !strings.Contains(changesJSON, `"field":"name"`) {
		t.Fatalf("unexpected team audit log: action=%s actor=%d changes=%s", action, actorID, changesJSON)
	}

	// 422 on empty or duplicate name
	code, errName, _ := e.req("PATCH", fmt.Sprintf("/api/v1/admin/teams/%d", team1ID), monTok, map[string]any{"name": " "})
	if code != 422 || errName.Errors["name"] == nil {
		t.Fatalf("expected 422 on name for empty name, got code=%d errs=%v", code, errName.Errors)
	}
	code, errDup, _ := e.req("PATCH", fmt.Sprintf("/api/v1/admin/teams/%d", team1ID), monTok, map[string]any{"name": "فريق ثانٍ"})
	if code != 422 || errDup.Errors["name"] == nil {
		t.Fatalf("expected 422 on name for duplicate name, got code=%d errs=%v", code, errDup.Errors)
	}

	// lead_id or other keys -> 403 for monitor; POST /admin/teams -> 403 for monitor
	code, _, _ = e.req("PATCH", fmt.Sprintf("/api/v1/admin/teams/%d", team1ID), monTok, map[string]any{"name": "x", "lead_id": nil})
	if code != 403 {
		t.Fatalf("expected 403 for monitor sending lead_id, got %d", code)
	}
	code, _, _ = e.req("POST", "/api/v1/admin/teams", monTok, map[string]any{"name": "فريق جديد"})
	if code != 403 {
		t.Fatalf("expected 403 for monitor POST /admin/teams, got %d", code)
	}
	code, _, _ = e.req("PATCH", fmt.Sprintf("/api/v1/admin/teams/%d", team1ID), leadTok, map[string]any{"name": "x"})
	if code != 403 {
		t.Fatalf("expected 403 for lead renaming team, got %d", code)
	}
}

func TestTrialTasksAndDeleteTeam(t *testing.T) {
	pw := "Password#1234"
	e := newTestEnv(t)

	e.seedUser("CEO", "ceo@example.com", "ceo", pw, nil, nil)
	mon1ID := e.seedUser("Monitor 1", "mon1@example.com", "monitor", pw, nil, nil)
	_ = e.seedUser("Monitor 2", "mon2@example.com", "monitor", pw, nil, nil)
	_ = e.seedUser("PM", "pm@example.com", "pm", pw, nil, nil)
	empID := e.seedUser("Emp", "emp@example.com", "employee", pw, nil, nil)

	ceoTok := e.login("ceo@example.com", pw)
	mon1Tok := e.login("mon1@example.com", pw)
	mon2Tok := e.login("mon2@example.com", pw)
	pmTok := e.login("pm@example.com", pw)
	empTok := e.login("emp@example.com", pw)

	code, t1Resp, _ := e.req("POST", "/api/v1/trials", mon1Tok, map[string]any{"name": "Team A", "started_on": "2026-11-01"})
	if code != 201 {
		t.Fatalf("create team A failed: %d", code)
	}
	var t1 map[string]any
	_ = json.Unmarshal(t1Resp.Data, &t1)
	t1ID := int64(t1["id"].(float64))

	code, t2Resp, _ := e.req("POST", "/api/v1/trials", mon1Tok, map[string]any{"name": "Team B", "started_on": "2026-11-01"})
	if code != 201 {
		t.Fatalf("create team B failed: %d", code)
	}
	var t2 map[string]any
	_ = json.Unmarshal(t2Resp.Data, &t2)
	t2ID := int64(t2["id"].(float64))

	code, m1Resp, _ := e.req("POST", fmt.Sprintf("/api/v1/trials/%d/members", t1ID), mon1Tok, map[string]any{"user_id": empID})
	if code != 201 {
		t.Fatalf("add member 1 failed: %d", code)
	}
	var m1 map[string]any
	_ = json.Unmarshal(m1Resp.Data, &m1)
	m1ID := int64(m1["id"].(float64))

	code, m2Resp, _ := e.req("POST", fmt.Sprintf("/api/v1/trials/%d/members", t2ID), mon1Tok, map[string]any{"name": "Stranger", "specialty": "QA"})
	if code != 201 {
		t.Fatalf("add member 2 failed: %d", code)
	}
	var m2 map[string]any
	_ = json.Unmarshal(m2Resp.Data, &m2)
	m2ID := int64(m2["id"].(float64))

	_, _, _ = e.req("POST", fmt.Sprintf("/api/v1/trials/members/%d/entries", m1ID), mon1Tok, map[string]any{"score": 4, "text": "Good"})

	// Create tasks: one assigned to m1 with future due, one for whole team
	futureDue1 := time.Now().UTC().AddDate(0, 0, 3).Format("2006-01-02")
	futureDue2 := time.Now().UTC().AddDate(0, 0, 1).Format("2006-01-02")

	code, tk1Resp, raw := e.req("POST", fmt.Sprintf("/api/v1/trials/%d/tasks", t1ID), mon1Tok, map[string]any{
		"title":     "  Design Login ",
		"note":      "Two variants",
		"member_id": m1ID,
		"due":       futureDue1,
	})
	if code != 201 {
		t.Fatalf("add trial task 1 failed (%d): %s", code, string(raw))
	}
	var tk1 map[string]any
	_ = json.Unmarshal(tk1Resp.Data, &tk1)
	tk1ID := int64(tk1["id"].(float64))
	if tk1["title"] != "Design Login" || tk1["note"] != "Two variants" || int64(tk1["member_id"].(float64)) != m1ID ||
		tk1["due"] != futureDue1 || tk1["status"] != "todo" || int64(tk1["created_by"].(float64)) != mon1ID {
		t.Fatalf("unexpected trial task 1: %v", tk1)
	}

	code, tk2Resp, raw := e.req("POST", fmt.Sprintf("/api/v1/trials/%d/tasks", t1ID), mon1Tok, map[string]any{
		"title":     "Read Handbook",
		"member_id": nil,
		"due":       futureDue2,
	})
	if code != 201 {
		t.Fatalf("add trial task 2 failed (%d): %s", code, string(raw))
	}
	var tk2 map[string]any
	_ = json.Unmarshal(tk2Resp.Data, &tk2)
	tk2ID := int64(tk2["id"].(float64))
	if _, hasMid := tk2["member_id"]; hasMid {
		t.Fatalf("expected member_id omitted for whole team task, got %v", tk2["member_id"])
	}

	// Linked employee gets 0 notifications & 0 tasks in /me/tasks
	var empNotifs int
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM notifications WHERE user_id = ?`, empID).Scan(&empNotifs)
	if empNotifs != 0 {
		t.Fatalf("expected 0 notifications for trial employee, got %d", empNotifs)
	}
	code, myResp, _ := e.req("GET", "/api/v1/me/tasks", empTok, nil)
	if code != 200 {
		t.Fatalf("GET /me/tasks failed: %d", code)
	}
	var myTasks []any
	_ = json.Unmarshal(myResp.Data, &myTasks)
	if len(myTasks) != 0 {
		t.Fatalf("expected 0 /me/tasks from trial tasks, got %v", myTasks)
	}

	// Update status: done sets done_at, doing clears done_at
	code, doneResp, _ := e.req("PATCH", fmt.Sprintf("/api/v1/trials/tasks/%d", tk1ID), mon1Tok, map[string]any{"status": "done"})
	if code != 200 {
		t.Fatalf("mark trial task done failed: %d", code)
	}
	var tkDone map[string]any
	_ = json.Unmarshal(doneResp.Data, &tkDone)
	if tkDone["status"] != "done" || tkDone["done_at"] == nil {
		t.Fatalf("expected status=done and done_at set, got %v", tkDone)
	}
	code, doingResp, _ := e.req("PATCH", fmt.Sprintf("/api/v1/trials/tasks/%d", tk1ID), mon1Tok, map[string]any{"status": "doing"})
	if code != 200 {
		t.Fatalf("mark trial task doing failed: %d", code)
	}
	var tkDoing map[string]any
	_ = json.Unmarshal(doingResp.Data, &tkDoing)
	if tkDoing["status"] != "doing" || tkDoing["done_at"] != nil {
		t.Fatalf("expected status=doing and done_at cleared, got %v", tkDoing)
	}

	// Clear note & due
	code, clrResp, _ := e.req("PATCH", fmt.Sprintf("/api/v1/trials/tasks/%d", tk1ID), mon1Tok, map[string]any{"note": "", "due": nil})
	if code != 200 {
		t.Fatalf("clear note/due failed: %d", code)
	}
	var tkCleared map[string]any
	_ = json.Unmarshal(clrResp.Data, &tkCleared)
	if tkCleared["note"] != nil || tkCleared["due"] != nil {
		t.Fatalf("expected note & due cleared, got %v", tkCleared)
	}

	// Detail sorting (doing tk1 first, then todo tk2) & GET /trials open_tasks
	code, detResp, _ := e.req("GET", fmt.Sprintf("/api/v1/trials/%d", t1ID), mon1Tok, nil)
	if code != 200 {
		t.Fatalf("GET detail failed: %d", code)
	}
	var det map[string]any
	_ = json.Unmarshal(detResp.Data, &det)
	tasks := det["tasks"].([]any)
	if len(tasks) != 2 || int64(tasks[0].(map[string]any)["id"].(float64)) != tk1ID || int64(tasks[1].(map[string]any)["id"].(float64)) != tk2ID {
		t.Fatalf("unexpected sorted trial tasks: %v", tasks)
	}
	code, listResp, _ := e.req("GET", "/api/v1/trials", mon1Tok, nil)
	if code != 200 {
		t.Fatalf("GET /trials failed: %d", code)
	}
	var tList []map[string]any
	_ = json.Unmarshal(listResp.Data, &tList)
	for _, row := range tList {
		if int64(row["id"].(float64)) == t1ID && int(row["open_tasks"].(float64)) != 2 {
			t.Fatalf("expected open_tasks=2 for team A, got %v", row)
		}
	}

	// Validation errors: empty title, member from other team, bad due, bad status
	code, e1, _ := e.req("POST", fmt.Sprintf("/api/v1/trials/%d/tasks", t1ID), mon1Tok, map[string]any{"title": "  "})
	if code != 422 || e1.Errors["title"] == nil {
		t.Fatalf("expected 422 on title, got %d %v", code, e1.Errors)
	}
	code, e2, _ := e.req("POST", fmt.Sprintf("/api/v1/trials/%d/tasks", t1ID), mon1Tok, map[string]any{"title": "x", "member_id": m2ID})
	if code != 422 || e2.Errors["member_id"] == nil {
		t.Fatalf("expected 422 on member_id, got %d %v", code, e2.Errors)
	}
	code, e3, _ := e.req("POST", fmt.Sprintf("/api/v1/trials/%d/tasks", t1ID), mon1Tok, map[string]any{"title": "x", "due": "2026-02-30"})
	if code != 422 || e3.Errors["due"] == nil {
		t.Fatalf("expected 422 on due, got %d %v", code, e3.Errors)
	}
	code, e4, _ := e.req("PATCH", fmt.Sprintf("/api/v1/trials/tasks/%d", tk1ID), mon1Tok, map[string]any{"status": "late"})
	if code != 422 || e4.Errors["status"] == nil {
		t.Fatalf("expected 422 on status, got %d %v", code, e4.Errors)
	}

	// Owner rule: PM and employee get 403; mon2 gets 404; CEO sees and manages every monitor's trial teams
	for _, tok := range []string{pmTok, empTok} {
		if c, _, _ := e.req("POST", fmt.Sprintf("/api/v1/trials/%d/tasks", t1ID), tok, map[string]any{"title": "x"}); c != 403 {
			t.Fatalf("expected 403 adding trial task, got %d", c)
		}
		if c, _, _ := e.req("PATCH", fmt.Sprintf("/api/v1/trials/tasks/%d", tk1ID), tok, map[string]any{"status": "done"}); c != 403 {
			t.Fatalf("expected 403 updating trial task, got %d", c)
		}
		if c, _, _ := e.req("DELETE", fmt.Sprintf("/api/v1/trials/%d", t1ID), tok, nil); c != 403 {
			t.Fatalf("expected 403 deleting trial team, got %d", c)
		}
	}
	if c, ceoListResp, _ := e.req("GET", "/api/v1/trials", ceoTok, nil); c != 200 {
		t.Fatalf("expected 200 for CEO GET /trials, got %d", c)
	} else {
		var ceoTeams []map[string]any
		_ = json.Unmarshal(ceoListResp.Data, &ceoTeams)
		if len(ceoTeams) != 2 {
			t.Fatalf("expected CEO to see all 2 monitor trial teams, got %d", len(ceoTeams))
		}
	}
	if c, _, _ := e.req("GET", fmt.Sprintf("/api/v1/trials/%d", t1ID), ceoTok, nil); c != 200 {
		t.Fatalf("expected 200 for CEO GET /trials/%d, got %d", t1ID, c)
	}
	if c, ceoTkResp, raw := e.req("POST", fmt.Sprintf("/api/v1/trials/%d/tasks", t1ID), ceoTok, map[string]any{"title": "CEO Task"}); c != 201 {
		t.Fatalf("expected 201 for CEO adding trial task, got %d: %s", c, string(raw))
	} else {
		var ceoTk map[string]any
		_ = json.Unmarshal(ceoTkResp.Data, &ceoTk)
		ceoTkID := int64(ceoTk["id"].(float64))
		if dc, _, _ := e.req("DELETE", fmt.Sprintf("/api/v1/trials/tasks/%d", ceoTkID), ceoTok, nil); dc != 200 {
			t.Fatalf("expected 200 for CEO deleting trial task, got %d", dc)
		}
	}
	if c, _, _ := e.req("POST", fmt.Sprintf("/api/v1/trials/%d/tasks", t1ID), mon2Tok, map[string]any{"title": "x"}); c != 404 {
		t.Fatalf("expected 404 for mon2 adding trial task, got %d", c)
	}
	if c, _, _ := e.req("PATCH", fmt.Sprintf("/api/v1/trials/tasks/%d", tk1ID), mon2Tok, map[string]any{"status": "done"}); c != 404 {
		t.Fatalf("expected 404 for mon2 updating trial task, got %d", c)
	}
	if c, _, _ := e.req("DELETE", fmt.Sprintf("/api/v1/trials/tasks/%d", tk1ID), mon2Tok, nil); c != 404 {
		t.Fatalf("expected 404 for mon2 deleting trial task, got %d", c)
	}
	if c, _, _ := e.req("DELETE", fmt.Sprintf("/api/v1/trials/%d", t1ID), mon2Tok, nil); c != 404 {
		t.Fatalf("expected 404 for mon2 deleting trial team, got %d", c)
	}

	// Deleting member moves their tasks to whole team (member_id -> nil)
	code, _, _ = e.req("DELETE", fmt.Sprintf("/api/v1/trials/members/%d", m1ID), mon1Tok, nil)
	if code != 200 {
		t.Fatalf("delete trial member failed: %d", code)
	}
	_, detResp2, _ := e.req("GET", fmt.Sprintf("/api/v1/trials/%d", t1ID), mon1Tok, nil)
	var det2 map[string]any
	_ = json.Unmarshal(detResp2.Data, &det2)
	if det2["tasks"].([]any)[0].(map[string]any)["member_id"] != nil {
		t.Fatalf("expected deleted member's task to move to whole team, got %v", det2["tasks"])
	}

	// Delete one task
	code, _, _ = e.req("DELETE", fmt.Sprintf("/api/v1/trials/tasks/%d", tk2ID), mon1Tok, nil)
	if code != 200 {
		t.Fatalf("delete trial task failed: %d", code)
	}

	// Send report to CEO before deleting team -> report stays after team deletion
	code, noteResp, raw := e.req("POST", "/api/v1/monitoring/notes", mon1Tok, map[string]any{
		"kind": "report", "title": "تقرير الفريق التجريبي: Team A", "body": "Summary", "about": map[string]any{"type": "general"}, "send": true,
	})
	if code != 201 {
		t.Fatalf("send trial report failed (%d): %s", code, string(raw))
	}
	var noteObj map[string]any
	_ = json.Unmarshal(noteResp.Data, &noteObj)
	noteID := int64(noteObj["id"].(float64))

	// Delete team A -> removes team, members, entries, tasks; team B and CEO report stay
	code, _, raw = e.req("DELETE", fmt.Sprintf("/api/v1/trials/%d", t1ID), mon1Tok, nil)
	if code != 200 {
		t.Fatalf("DELETE /trials/%d failed (%d): %s", t1ID, code, string(raw))
	}
	code, _, _ = e.req("GET", fmt.Sprintf("/api/v1/trials/%d", t1ID), mon1Tok, nil)
	if code != 404 {
		t.Fatalf("expected 404 after deleting trial team, got %d", code)
	}
	var tCnt, mCnt, tkCnt, nCnt int
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM trial_teams`).Scan(&tCnt)
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM trial_members`).Scan(&mCnt)
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM trial_tasks`).Scan(&tkCnt)
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM monitor_notes WHERE id = ?`, noteID).Scan(&nCnt)
	if tCnt != 1 || mCnt != 1 || tkCnt != 0 || nCnt != 1 {
		t.Fatalf("unexpected post-delete counts: teams=%d members=%d tasks=%d notes=%d", tCnt, mCnt, tkCnt, nCnt)
	}
}

func TestMonitorChoosesCEOToLeadNewProject(t *testing.T) {
	pw := "Password#1234"
	e := newTestEnv(t)

	ceoID := e.seedUser("CEO", "ceo@example.com", "ceo", pw, nil, nil)
	ceo2ID := e.seedUser("CEO 2", "ceo2@example.com", "ceo", pw, nil, nil)
	inactCeoID := e.seedUser("Inactive CEO", "ceoinact@example.com", "ceo", pw, nil, nil)
	_, _ = e.db.Exec(`UPDATE users SET active = 0 WHERE id = ?`, inactCeoID)
	pmID := e.seedUser("PM", "pm@example.com", "pm", pw, nil, nil)
	monID := e.seedUser("Monitor", "mon@example.com", "monitor", pw, nil, nil)
	empID := e.seedUser("Emp", "emp@example.com", "employee", pw, nil, nil)
	_ = monID

	monTok := e.login("mon@example.com", pw)
	ceoTok := e.login("ceo@example.com", pw)

	// 1. Monitor creates a project led by an active CEO -> 201
	code, pResp, raw := e.req("POST", "/api/v1/projects", monTok, map[string]any{
		"name":        "CEO Led Project",
		"description": "Created by monitor",
		"pm_id":       ceoID,
		"start":       "2026-01-01",
		"end":         "2026-12-31",
		"member_ids":  []int64{empID},
	})
	if code != 201 {
		t.Fatalf("monitor create project with CEO pm_id failed (%d): %s", code, string(raw))
	}
	var proj map[string]any
	_ = json.Unmarshal(pResp.Data, &proj)
	pid := int64(proj["id"].(float64))
	if int64(proj["pm_id"].(float64)) != ceoID {
		t.Fatalf("expected pm_id=%d, got %v", ceoID, proj["pm_id"])
	}

	// 2. Monitor cannot choose inactive CEO or employee -> 422 on pm_id
	for _, badPM := range []int64{inactCeoID, empID} {
		code, errResp, _ := e.req("POST", "/api/v1/projects", monTok, map[string]any{
			"name": "Bad PM", "description": "d", "pm_id": badPM, "start": "2026-01-01", "end": "2026-12-31",
		})
		if code != 422 || errResp.Errors["pm_id"] == nil {
			t.Fatalf("expected 422 on pm_id=%d for monitor, got code=%d errs=%v", badPM, code, errResp.Errors)
		}
	}

	// 3. CEO creating a project stays pm or lead only -> 422 on pm_id=ceoID
	code, ceoErr, _ := e.req("POST", "/api/v1/projects", ceoTok, map[string]any{
		"name": "CEO Self Project", "description": "d", "pm_id": ceoID, "start": "2026-01-01", "end": "2026-12-31",
	})
	if code != 422 || ceoErr.Errors["pm_id"] == nil {
		t.Fatalf("expected 422 when CEO chooses CEO as pm_id, got code=%d errs=%v", code, ceoErr.Errors)
	}

	// 4. PATCH /projects/:id on CEO-led project without pm_id -> 200
	code, _, raw = e.req("PATCH", fmt.Sprintf("/api/v1/projects/%d", pid), ceoTok, map[string]any{
		"name": "CEO Led Project Renamed",
	})
	if code != 200 {
		t.Fatalf("PATCH without pm_id on CEO-led project failed (%d): %s", code, string(raw))
	}

	// 5. PATCH /projects/:id sending the same pm_id (ceoID) -> 200 (skip pm_id check when unchanged)
	code, _, raw = e.req("PATCH", fmt.Sprintf("/api/v1/projects/%d", pid), ceoTok, map[string]any{
		"name":  "CEO Led Project Same PM",
		"pm_id": ceoID,
	})
	if code != 200 {
		t.Fatalf("PATCH with unchanged CEO pm_id failed (%d): %s", code, string(raw))
	}

	// 6. PATCH /projects/:id changing pm_id to another CEO -> 422 on pm_id (PATCH stays pm or lead only)
	code, patchErr, _ := e.req("PATCH", fmt.Sprintf("/api/v1/projects/%d", pid), ceoTok, map[string]any{
		"pm_id": ceo2ID,
	})
	if code != 422 || patchErr.Errors["pm_id"] == nil {
		t.Fatalf("expected 422 changing pm_id to another CEO on PATCH, got code=%d errs=%v", code, patchErr.Errors)
	}

	// 7. PATCH /projects/:id changing pm_id to active PM -> 200
	code, upResp, raw := e.req("PATCH", fmt.Sprintf("/api/v1/projects/%d", pid), ceoTok, map[string]any{
		"pm_id": pmID,
	})
	if code != 200 {
		t.Fatalf("PATCH changing pm_id to PM failed (%d): %s", code, string(raw))
	}
	var updated map[string]any
	_ = json.Unmarshal(upResp.Data, &updated)
	if int64(updated["pm_id"].(float64)) != pmID {
		t.Fatalf("expected pm_id=%d after PATCH, got %v", pmID, updated["pm_id"])
	}
}

func TestMonitorRenamesProject(t *testing.T) {
	pw := "Password#1234"
	e := newTestEnv(t)

	pmID := e.seedUser("PM", "pm@example.com", "pm", pw, nil, nil)
	monID := e.seedUser("Monitor", "mon@example.com", "monitor", pw, nil, nil)
	empID := e.seedUser("Emp", "emp@example.com", "employee", pw, nil, nil)

	pmTok := e.login("pm@example.com", pw)
	monTok := e.login("mon@example.com", pw)
	empTok := e.login("emp@example.com", pw)

	code, pResp, raw := e.req("POST", "/api/v1/projects", pmTok, map[string]any{
		"name":        "Original Project",
		"description": "Desc",
		"pm_id":       pmID,
		"start":       "2026-01-01",
		"end":         "2026-12-31",
		"member_ids":  []int64{empID},
	})
	if code != 201 {
		t.Fatalf("create project failed (%d): %s", code, string(raw))
	}
	var proj map[string]any
	_ = json.Unmarshal(pResp.Data, &proj)
	pid := int64(proj["id"].(float64))

	// 1. Monitor renames (name and name_en): 200, and details event has to = "name,name_en" with monitor as actor
	code, upResp, raw := e.req("PATCH", fmt.Sprintf("/api/v1/projects/%d", pid), monTok, map[string]any{
		"name":    "  Renamed Project  ",
		"name_en": "Renamed EN",
	})
	if code != 200 {
		t.Fatalf("monitor rename project failed (%d): %s", code, string(raw))
	}
	var updated map[string]any
	_ = json.Unmarshal(upResp.Data, &updated)
	if updated["name"] != "Renamed Project" || updated["name_en"] != "Renamed EN" {
		t.Fatalf("unexpected renamed project: %v", updated)
	}

	code, hResp, _ := e.req("GET", fmt.Sprintf("/api/v1/projects/%d/history", pid), monTok, nil)
	if code != 200 {
		t.Fatalf("GET project history failed: %d", code)
	}
	var hist []map[string]any
	_ = json.Unmarshal(hResp.Data, &hist)
	last := hist[len(hist)-1]
	if last["kind"] != "details" || last["to"] != "name,name_en" || int64(last["actor_id"].(float64)) != monID {
		t.Fatalf("unexpected project details event: %v", last)
	}

	// 2. Monitor sends empty name: 422 on name
	code, errResp, _ := e.req("PATCH", fmt.Sprintf("/api/v1/projects/%d", pid), monTok, map[string]any{
		"name": "   ",
	})
	if code != 422 || errResp.Errors["name"] == nil {
		t.Fatalf("expected 422 on name for empty name, got code=%d errs=%v", code, errResp.Errors)
	}

	// 3. Monitor sends name + description: 403
	code, _, _ = e.req("PATCH", fmt.Sprintf("/api/v1/projects/%d", pid), monTok, map[string]any{
		"name":        "Blocked",
		"description": "Not allowed",
	})
	if code != 403 {
		t.Fatalf("expected 403 when monitor sends description, got %d", code)
	}

	// 4. Employee renames: 403
	code, _, _ = e.req("PATCH", fmt.Sprintf("/api/v1/projects/%d", pid), empTok, map[string]any{
		"name": "Employee Rename",
	})
	if code != 403 {
		t.Fatalf("expected 403 when employee renames project, got %d", code)
	}
}

func TestAttachmentUploadLimit50MBAndJam(t *testing.T) {
	if attachments.MaxFileBytes != 50*1024*1024 {
		t.Fatalf("expected MaxFileBytes=50MB, got %d", attachments.MaxFileBytes)
	}
	pw := "Password#1234"
	e := newTestEnv(t)

	pmID := e.seedUser("PM", "pm@example.com", "pm", pw, nil, nil)
	pmTok := e.login("pm@example.com", pw)

	code, pResp, raw := e.req("POST", "/api/v1/projects", pmTok, map[string]any{
		"name":        "Upload Limit Project",
		"description": "d",
		"pm_id":       pmID,
		"start":       "2026-01-01",
		"end":         "2026-12-31",
	})
	if code != 201 {
		t.Fatalf("create project failed (%d): %s", code, string(raw))
	}
	var proj map[string]any
	_ = json.Unmarshal(pResp.Data, &proj)
	pid := int64(proj["id"].(float64))

	uploadBytes := func(filename string, content []byte) (int, apiResp, []byte) {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, err := mw.CreateFormFile("file", filename)
		if err != nil {
			t.Fatalf("CreateFormFile: %v", err)
		}
		if _, err := fw.Write(content); err != nil {
			t.Fatalf("Write: %v", err)
		}
		_ = mw.Close()

		req, err := http.NewRequest("POST", fmt.Sprintf("%s/api/v1/projects/%d/attachments", e.srv.URL, pid), &buf)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+pmTok)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("Accept-Language", "en")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		var parsed apiResp
		_ = json.Unmarshal(body, &parsed)
		return resp.StatusCode, parsed, body
	}

	// 40 MB upload succeeds under the 50 MB limit
	fortyMB := bytes.Repeat([]byte("a"), 40*1024*1024)
	code, _, raw = uploadBytes("forty.txt", fortyMB)
	if code != 201 {
		t.Fatalf("expected 201 for 40 MB upload, got %d: %s", code, string(raw))
	}

	// 51 MB upload fails with 422 on file mentioning 50 MB
	fiftyOneMB := bytes.Repeat([]byte("a"), 51*1024*1024)
	code, errResp, raw := uploadBytes("over.txt", fiftyOneMB)
	if code != 422 || errResp.Errors["file"] == nil || !strings.Contains(fmt.Sprint(errResp.Errors["file"]), "50 MB") {
		t.Fatalf("expected 422 on file with 50 MB message, got code=%d raw=%s", code, string(raw))
	}

	// Empty file fails with 422
	code, emptyResp, _ := uploadBytes("empty.txt", []byte{})
	if code != 422 || emptyResp.Errors["file"] == nil {
		t.Fatalf("expected 422 on empty file, got %d %v", code, emptyResp.Errors)
	}

	// notes.jam succeeds (201) and downloads as attachment with application/octet-stream
	code, jamResp, raw := uploadBytes("notes.jam", []byte{0x01, 0x02, 0x03, 0x04})
	if code != 201 {
		t.Fatalf("expected 201 for notes.jam, got %d: %s", code, string(raw))
	}
	var jamObj map[string]any
	_ = json.Unmarshal(jamResp.Data, &jamObj)
	if jamObj["mime"] != "application/octet-stream" {
		t.Fatalf("expected application/octet-stream for .jam, got %v", jamObj["mime"])
	}
	dlReq, _ := http.NewRequest("GET", jamObj["url"].(string), nil)
	dlReq.Header.Set("Origin", "https://follow.ama8.uk")
	dlResp, err := http.DefaultClient.Do(dlReq)
	if err != nil {
		t.Fatalf("download .jam failed: %v", err)
	}
	_ = dlResp.Body.Close()
	if dlResp.StatusCode != 200 || !strings.Contains(dlResp.Header.Get("Content-Disposition"), "attachment") {
		t.Fatalf("expected 200 attachment download for .jam, got status=%d disp=%q", dlResp.StatusCode, dlResp.Header.Get("Content-Disposition"))
	}

	// notes.exe still fails with 422
	code, exeResp, _ := uploadBytes("notes.exe", []byte("MZ\x90\x00"))
	if code != 422 || exeResp.Errors["file"] == nil {
		t.Fatalf("expected 422 for notes.exe, got %d %v", code, exeResp.Errors)
	}
}

func TestReopenCompletedProject(t *testing.T) {
	pw := "Password#1234"
	e := newTestEnv(t)

	pmID := e.seedUser("PM", "pm@example.com", "pm", pw, nil, nil)
	monID := e.seedUser("Monitor", "mon@example.com", "monitor", pw, nil, nil)
	empID := e.seedUser("Emp", "emp@example.com", "employee", pw, nil, nil)

	pmTok := e.login("pm@example.com", pw)
	monTok := e.login("mon@example.com", pw)
	empTok := e.login("emp@example.com", pw)

	code, pResp, raw := e.req("POST", "/api/v1/projects", pmTok, map[string]any{
		"name":        "Reopen Project",
		"description": "d",
		"pm_id":       pmID,
		"start":       "2026-01-01",
		"end":         "2026-12-31",
		"member_ids":  []int64{empID},
	})
	if code != 201 {
		t.Fatalf("create project failed (%d): %s", code, string(raw))
	}
	var proj map[string]any
	_ = json.Unmarshal(pResp.Data, &proj)
	pid := int64(proj["id"].(float64))

	// Reopening an active project -> 409 BAD_STATE (after 403 check for employee)
	code, _, _ = e.req("POST", fmt.Sprintf("/api/v1/projects/%d/reopen", pid), empTok, nil)
	if code != 403 {
		t.Fatalf("expected 403 for employee reopening active project, got %d", code)
	}
	code, conflictResp, _ := e.req("POST", fmt.Sprintf("/api/v1/projects/%d/reopen", pid), monTok, nil)
	if code != 409 || conflictResp.Code != "BAD_STATE" {
		t.Fatalf("expected 409 BAD_STATE reopening active project, got code=%d bodyCode=%s", code, conflictResp.Code)
	}

	// End project, add a closing note, then reopen as monitor
	code, _, raw = e.req("POST", fmt.Sprintf("/api/v1/projects/%d/end", pid), monTok, map[string]any{"note": "Done for now"})
	if code != 200 {
		t.Fatalf("end project failed (%d): %s", code, string(raw))
	}
	code, _, raw = e.req("POST", fmt.Sprintf("/api/v1/projects/%d/notes", pid), monTok, map[string]any{"body": "Closing note stays"})
	if code != 201 {
		t.Fatalf("add closing note failed (%d): %s", code, string(raw))
	}

	// Employee on done project -> 403
	code, _, _ = e.req("POST", fmt.Sprintf("/api/v1/projects/%d/reopen", pid), empTok, nil)
	if code != 403 {
		t.Fatalf("expected 403 for employee reopening done project, got %d", code)
	}

	// 301-character note -> 422 on note
	tooLong := strings.Repeat("a", 301)
	code, noteErr, _ := e.req("POST", fmt.Sprintf("/api/v1/projects/%d/reopen", pid), monTok, map[string]any{"note": tooLong})
	if code != 422 || noteErr.Errors["note"] == nil {
		t.Fatalf("expected 422 on note for 301 chars, got code=%d errs=%v", code, noteErr.Errors)
	}

	// Monitor reopens done project -> 200, state active, event done -> active with note, closing notes stay
	code, reResp, raw := e.req("POST", fmt.Sprintf("/api/v1/projects/%d/reopen", pid), monTok, map[string]any{"note": "  Need phase 2  "})
	if code != 200 {
		t.Fatalf("monitor reopen failed (%d): %s", code, string(raw))
	}
	var reopened map[string]any
	_ = json.Unmarshal(reResp.Data, &reopened)
	if reopened["state"] != "active" {
		t.Fatalf("expected state=active, got %v", reopened["state"])
	}

	code, hResp, _ := e.req("GET", fmt.Sprintf("/api/v1/projects/%d/history", pid), monTok, nil)
	if code != 200 {
		t.Fatalf("GET project history failed: %d", code)
	}
	var hist []map[string]any
	_ = json.Unmarshal(hResp.Data, &hist)
	last := hist[len(hist)-1]
	if last["kind"] != "state" || last["from"] != "done" || last["to"] != "active" ||
		last["note"] != "Need phase 2" || int64(last["actor_id"].(float64)) != monID {
		t.Fatalf("unexpected reopen event: %v", last)
	}

	code, nResp, _ := e.req("GET", fmt.Sprintf("/api/v1/projects/%d/notes", pid), monTok, nil)
	if code != 200 {
		t.Fatalf("GET closing notes failed: %d", code)
	}
	var notes []map[string]any
	_ = json.Unmarshal(nResp.Data, &notes)
	if len(notes) != 1 || notes[0]["body"] != "Closing note stays" {
		t.Fatalf("expected closing notes preserved after reopen, got %v", notes)
	}
}

func TestProjectCreatedByAndMonitorChangesLeader(t *testing.T) {
	pw := "Password#1234"
	e := newTestEnv(t)

	ceoID := e.seedUser("CEO", "ceo@example.com", "ceo", pw, nil, nil)
	pmID := e.seedUser("PM", "pm@example.com", "pm", pw, nil, nil)
	leadID := e.seedUser("Lead", "lead@example.com", "lead", pw, nil, nil)
	monID := e.seedUser("Monitor", "mon@example.com", "monitor", pw, nil, nil)
	empID := e.seedUser("Emp", "emp@example.com", "employee", pw, nil, nil)

	ceoTok := e.login("ceo@example.com", pw)
	monTok := e.login("mon@example.com", pw)

	// 1. Monitor creates a project -> created_by = her id (in create, list, show)
	code, pResp, raw := e.req("POST", "/api/v1/projects", monTok, map[string]any{
		"name":        "Monitor Owned Project",
		"description": "d",
		"pm_id":       pmID,
		"start":       "2026-01-01",
		"end":         "2026-12-31",
		"member_ids":  []int64{empID},
	})
	if code != 201 {
		t.Fatalf("monitor create project failed (%d): %s", code, string(raw))
	}
	var monProj map[string]any
	_ = json.Unmarshal(pResp.Data, &monProj)
	monPID := int64(monProj["id"].(float64))
	if int64(monProj["created_by"].(float64)) != monID {
		t.Fatalf("expected created_by=%d on create, got %v", monID, monProj["created_by"])
	}

	code, listResp, _ := e.req("GET", "/api/v1/projects", monTok, nil)
	if code != 200 {
		t.Fatalf("GET /projects failed: %d", code)
	}
	var plist []map[string]any
	_ = json.Unmarshal(listResp.Data, &plist)
	if len(plist) != 1 || int64(plist[0]["created_by"].(float64)) != monID {
		t.Fatalf("expected created_by=%d in GET /projects, got %v", monID, plist)
	}

	// 2. Monitor changes pm_id on her own project to a lead, then to the CEO, with note -> 200
	code, up1Resp, raw := e.req("PATCH", fmt.Sprintf("/api/v1/projects/%d", monPID), monTok, map[string]any{
		"pm_id": leadID,
		"note":  "Lead takes over",
	})
	if code != 200 {
		t.Fatalf("monitor change pm_id to lead failed (%d): %s", code, string(raw))
	}
	var up1 map[string]any
	_ = json.Unmarshal(up1Resp.Data, &up1)
	if int64(up1["pm_id"].(float64)) != leadID || int64(up1["created_by"].(float64)) != monID {
		t.Fatalf("unexpected project after leader change to lead: %v", up1)
	}
	mems1 := toInt64List(up1["member_ids"])
	hasOldPM, hasNewLead := false, false
	for _, mid := range mems1 {
		if mid == pmID {
			hasOldPM = true
		}
		if mid == leadID {
			hasNewLead = true
		}
	}
	if !hasOldPM || !hasNewLead {
		t.Fatalf("expected old PM (%d) and new lead (%d) in member_ids, got %v", pmID, leadID, mems1)
	}

	code, up2Resp, raw := e.req("PATCH", fmt.Sprintf("/api/v1/projects/%d", monPID), monTok, map[string]any{
		"pm_id": ceoID,
		"note":  "CEO leads directly",
	})
	if code != 200 {
		t.Fatalf("monitor change pm_id to CEO failed (%d): %s", code, string(raw))
	}
	var up2 map[string]any
	_ = json.Unmarshal(up2Resp.Data, &up2)
	if int64(up2["pm_id"].(float64)) != ceoID {
		t.Fatalf("expected pm_id=%d, got %v", ceoID, up2["pm_id"])
	}

	// Verify pm history event, audit log, and project_pm notification
	code, hResp, _ := e.req("GET", fmt.Sprintf("/api/v1/projects/%d/history", monPID), monTok, nil)
	if code != 200 {
		t.Fatalf("GET history failed: %d", code)
	}
	var hist []map[string]any
	_ = json.Unmarshal(hResp.Data, &hist)
	last := hist[len(hist)-1]
	if last["kind"] != "pm" || last["from"] != fmt.Sprint(leadID) || last["to"] != fmt.Sprint(ceoID) ||
		last["note"] != "CEO leads directly" || int64(last["actor_id"].(float64)) != monID {
		t.Fatalf("unexpected pm history event: %v", last)
	}
	var auditActor int64
	_ = e.db.QueryRow(`SELECT actor_id FROM audit_logs WHERE action = 'project_pm_changed' AND target_id = ? ORDER BY id DESC LIMIT 1`, monPID).Scan(&auditActor)
	if auditActor != monID {
		t.Fatalf("expected audit actor=%d, got %d", monID, auditActor)
	}
	var pmNotifCnt int
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM notifications WHERE kind = 'project_pm' AND project_id = ? AND user_id = ?`, monPID, ceoID).Scan(&pmNotifCnt)
	if pmNotifCnt == 0 {
		t.Fatalf("expected project_pm notification for new leader CEO")
	}

	// 3. Monitor picks an employee -> 422 on pm_id
	code, empErr, _ := e.req("PATCH", fmt.Sprintf("/api/v1/projects/%d", monPID), monTok, map[string]any{
		"pm_id": empID,
	})
	if code != 422 || empErr.Errors["pm_id"] == nil {
		t.Fatalf("expected 422 on pm_id for employee, got code=%d errs=%v", code, empErr.Errors)
	}

	// 4. Monitor sends pm_id + description on her own project -> 403
	code, _, _ = e.req("PATCH", fmt.Sprintf("/api/v1/projects/%d", monPID), monTok, map[string]any{
		"pm_id":       pmID,
		"description": "Not allowed",
	})
	if code != 403 {
		t.Fatalf("expected 403 when monitor sends pm_id + description, got %d", code)
	}

	// 5. Monitor on a project the CEO created -> 403
	code, ceoProjResp, raw := e.req("POST", "/api/v1/projects", ceoTok, map[string]any{
		"name":        "CEO Created Project",
		"description": "d",
		"pm_id":       pmID,
		"start":       "2026-01-01",
		"end":         "2026-12-31",
	})
	if code != 201 {
		t.Fatalf("CEO create project failed (%d): %s", code, string(raw))
	}
	var ceoProj map[string]any
	_ = json.Unmarshal(ceoProjResp.Data, &ceoProj)
	ceoPID := int64(ceoProj["id"].(float64))
	if int64(ceoProj["created_by"].(float64)) != ceoID {
		t.Fatalf("expected created_by=%d on CEO project, got %v", ceoID, ceoProj["created_by"])
	}
	code, _, _ = e.req("PATCH", fmt.Sprintf("/api/v1/projects/%d", ceoPID), monTok, map[string]any{
		"pm_id": leadID,
	})
	if code != 403 {
		t.Fatalf("expected 403 when monitor changes pm_id on CEO-created project, got %d", code)
	}

	// 6. Backfill check: clearing created_by on monPID and running EnsureChatExtensions restores it from project_events
	if _, err := e.db.Exec(`UPDATE projects SET created_by = NULL WHERE id = ?`, monPID); err != nil {
		t.Fatalf("clear created_by failed: %v", err)
	}
	if err := e.db.EnsureChatExtensions(context.Background()); err != nil {
		t.Fatalf("EnsureChatExtensions failed: %v", err)
	}
	code, showResp, _ := e.req("GET", fmt.Sprintf("/api/v1/projects/%d", monPID), monTok, nil)
	if code != 200 {
		t.Fatalf("GET project after backfill failed: %d", code)
	}
	var shown map[string]any
	_ = json.Unmarshal(showResp.Data, &shown)
	if int64(shown["created_by"].(float64)) != monID {
		t.Fatalf("expected backfilled created_by=%d, got %v", monID, shown["created_by"])
	}
}

func toInt64List(v any) []int64 {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]int64, 0, len(arr))
	for _, x := range arr {
		if f, ok := x.(float64); ok {
			out = append(out, int64(f))
		}
	}
	return out
}
