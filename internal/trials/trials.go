package trials

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/mail"
	"sort"
	"strconv"
	"strings"
	"time"

	"followapi/internal/dbx"
	"followapi/internal/httpx"
	"followapi/internal/store"
	"followapi/internal/support"
)

type Service struct {
	db *dbx.DB
}

func New(db *dbx.DB) *Service {
	return &Service{db: db}
}

type teamRow struct {
	id        int64
	name      string
	goal      *string
	startedOn string
	status    string
	endedOn   *string
	createdBy int64
	createdAt *time.Time
}

func (t teamRow) toJSON() map[string]any {
	return store.CleanMap(map[string]any{
		"id":         t.id,
		"name":       t.name,
		"goal":       t.goal,
		"started_on": t.startedOn,
		"status":     t.status,
		"ended_on":   t.endedOn,
		"created_by": t.createdBy,
		"created_at": store.IsoTime(t.createdAt),
	})
}

type memberRow struct {
	id        int64
	teamID    int64
	userID    *int64
	name      string
	specialty string
	phone     *string
	email     *string
	joinedOn  string
	decision  string
	createdAt *time.Time
}

func (m memberRow) toJSON() map[string]any {
	return store.CleanMap(map[string]any{
		"id":         m.id,
		"team_id":    m.teamID,
		"user_id":    m.userID,
		"name":       m.name,
		"specialty":  m.specialty,
		"phone":      m.phone,
		"email":      m.email,
		"joined_on":  m.joinedOn,
		"decision":   m.decision,
		"created_at": store.IsoTime(m.createdAt),
	})
}

type entryRow struct {
	id       int64
	memberID int64
	score    *int
	text     *string
	byID     int64
	at       *time.Time
}

func (e entryRow) toJSON() map[string]any {
	return store.CleanMap(map[string]any{
		"id":        e.id,
		"member_id": e.memberID,
		"score":     e.score,
		"text":      e.text,
		"by_id":     e.byID,
		"at":        store.IsoTime(e.at),
	})
}

type trialTaskRow struct {
	id        int64
	teamID    int64
	title     string
	note      *string
	memberID  *int64
	due       *string
	status    string
	doneAt    *time.Time
	createdBy int64
	createdAt *time.Time
}

func (tk trialTaskRow) toJSON() map[string]any {
	return store.CleanMap(map[string]any{
		"id":         tk.id,
		"team_id":    tk.teamID,
		"title":      tk.title,
		"note":       tk.note,
		"member_id":  tk.memberID,
		"due":        tk.due,
		"status":     tk.status,
		"done_at":    store.IsoTime(tk.doneAt),
		"created_by": tk.createdBy,
		"created_at": store.IsoTime(tk.createdAt),
	})
}

func canUseTrials(u *store.User) bool {
	return u.Role == "monitor" || u.IsCEO()
}

func (s *Service) HandleIndex(w http.ResponseWriter, r *http.Request) {
	u := httpx.UserFrom(r.Context())
	if !canUseTrials(u) {
		httpx.HandleErr(w, r, httpx.ErrForbidden("api.trials.forbidden"))
		return
	}
	var (
		rows *sql.Rows
		err  error
	)
	if u.IsCEO() {
		rows, err = s.db.QueryContext(r.Context(), `
			SELECT id, name, goal, started_on, status, ended_on, created_by, created_at
			FROM trial_teams
			ORDER BY CASE WHEN status = 'running' THEN 0 ELSE 1 END, created_at DESC, id DESC
		`)
	} else {
		rows, err = s.db.QueryContext(r.Context(), `
			SELECT id, name, goal, started_on, status, ended_on, created_by, created_at
			FROM trial_teams
			WHERE created_by = ?
			ORDER BY CASE WHEN status = 'running' THEN 0 ELSE 1 END, created_at DESC, id DESC
		`, u.ID)
	}
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	var teams []teamRow
	var teamIDs []int64
	for rows.Next() {
		if t, serr := scanTeam(rows); serr == nil {
			teams = append(teams, t)
			teamIDs = append(teamIDs, t.id)
		}
	}
	_ = rows.Close()

	membersByTeam := map[int64][]memberRow{}
	entriesByMember := map[int64][]entryRow{}
	openTasksByTeam := map[int64]int{}
	if len(teamIDs) > 0 {
		membersByTeam, entriesByMember = s.loadMembersAndEntries(r.Context(), teamIDs)
		openTasksByTeam = s.loadOpenTaskCounts(r.Context(), teamIDs)
	}

	out := make([]map[string]any, 0, len(teams))
	for _, t := range teams {
		mems := membersByTeam[t.id]
		var scores []int
		entryCount := 0
		accepted := 0
		for _, m := range mems {
			if m.decision == "accepted" {
				accepted++
			}
			for _, e := range entriesByMember[m.id] {
				entryCount++
				if e.score != nil {
					scores = append(scores, *e.score)
				}
			}
		}
		row := t.toJSON()
		row["members"] = len(mems)
		if len(scores) > 0 {
			sum := 0
			for _, sv := range scores {
				sum += sv
			}
			row["average"] = math.Round((float64(sum)/float64(len(scores)))*10) / 10
		}
		row["entries"] = entryCount
		row["accepted"] = accepted
		row["open_tasks"] = openTasksByTeam[t.id]
		out = append(out, row)
	}
	httpx.Success(w, out)
}

func (s *Service) HandleCreateTeam(w http.ResponseWriter, r *http.Request) {
	u := httpx.UserFrom(r.Context())
	if !canUseTrials(u) {
		httpx.HandleErr(w, r, httpx.ErrForbidden("api.trials.forbidden"))
		return
	}
	input, err := httpx.DecodeMap(r)
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	name, err := checkTeamName(input["name"])
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	goal, err := checkGoal(input)
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	startedOn, err := checkPastOrToday(input["started_on"], "started_on", true)
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	nowStr := dbx.FormatDBTime(time.Now().UTC())
	res, err := s.db.ExecContext(r.Context(), `
		INSERT INTO trial_teams (name, goal, started_on, status, ended_on, created_by, created_at, updated_at)
		VALUES (?, ?, ?, 'running', NULL, ?, ?, ?)
	`, name, goal, *startedOn, u.ID, nowStr, nowStr)
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	id, _ := res.LastInsertId()
	t, _ := s.loadTeamFor(r.Context(), u, id)
	httpx.Success(w, t.toJSON(), http.StatusCreated)
}

func (s *Service) HandleDetail(w http.ResponseWriter, r *http.Request) {
	u := httpx.UserFrom(r.Context())
	id, err := httpx.URLInt64(r, "id")
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	t, err := s.loadTeamFor(r.Context(), u, id)
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	membersByTeam, entriesByMember := s.loadMembersAndEntries(r.Context(), []int64{t.id})
	mems := membersByTeam[t.id]

	var allEntries []entryRow
	memberOut := make([]map[string]any, 0, len(mems))
	for _, m := range mems {
		mine := entriesByMember[m.id]
		var scores []int
		notes := 0
		var lastAt *time.Time
		for _, e := range mine {
			allEntries = append(allEntries, e)
			if e.score != nil {
				scores = append(scores, *e.score)
			}
			if e.text != nil && *e.text != "" {
				notes++
			}
			if e.at != nil && (lastAt == nil || e.at.After(*lastAt)) {
				cp := *e.at
				lastAt = &cp
			}
		}
		bm := m.toJSON()
		if len(scores) > 0 {
			sum := 0
			for _, sv := range scores {
				sum += sv
			}
			bm["average"] = math.Round((float64(sum)/float64(len(scores)))*10) / 10
		}
		bm["scores"] = len(scores)
		bm["notes"] = notes
		if lastAt != nil {
			bm["last_at"] = store.IsoTime(lastAt)
		}
		memberOut = append(memberOut, store.CleanMap(bm))
	}

	sort.SliceStable(allEntries, func(i, j int) bool {
		ti := int64(0)
		tj := int64(0)
		if allEntries[i].at != nil {
			ti = allEntries[i].at.Unix()
		}
		if allEntries[j].at != nil {
			tj = allEntries[j].at.Unix()
		}
		if ti != tj {
			return tj < ti
		}
		return allEntries[j].id < allEntries[i].id
	})

	entriesOut := make([]map[string]any, 0, len(allEntries))
	for _, e := range allEntries {
		entriesOut = append(entriesOut, e.toJSON())
	}

	tasks := s.loadTasksForTeam(r.Context(), t.id)
	tasksOut := make([]map[string]any, 0, len(tasks))
	for _, tk := range tasks {
		tasksOut = append(tasksOut, tk.toJSON())
	}

	httpx.Success(w, map[string]any{
		"team":    t.toJSON(),
		"members": memberOut,
		"entries": entriesOut,
		"tasks":   tasksOut,
	})
}

func (s *Service) HandleDeleteTeam(w http.ResponseWriter, r *http.Request) {
	u := httpx.UserFrom(r.Context())
	id, err := httpx.URLInt64(r, "id")
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	if _, err := s.loadTeamFor(r.Context(), u, id); err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	err = s.db.Tx(r.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(r.Context(), `DELETE FROM trial_tasks WHERE team_id = ?`, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(r.Context(), `DELETE FROM trial_entries WHERE member_id IN (SELECT id FROM trial_members WHERE team_id = ?)`, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(r.Context(), `DELETE FROM trial_members WHERE team_id = ?`, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(r.Context(), `DELETE FROM trial_teams WHERE id = ?`, id)
		return err
	})
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	httpx.Success(w, nil)
}

func (s *Service) HandleUpdateTeam(w http.ResponseWriter, r *http.Request) {
	u := httpx.UserFrom(r.Context())
	id, err := httpx.URLInt64(r, "id")
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	t, err := s.loadTeamFor(r.Context(), u, id)
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	patch, err := httpx.DecodeMap(r)
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	if _, ok := patch["name"]; ok {
		nm, err := checkTeamName(patch["name"])
		if err != nil {
			httpx.HandleErr(w, r, err)
			return
		}
		t.name = nm
	}
	if _, ok := patch["goal"]; ok {
		g, err := checkGoal(patch)
		if err != nil {
			httpx.HandleErr(w, r, err)
			return
		}
		t.goal = g
	}
	if _, ok := patch["started_on"]; ok {
		so, err := checkPastOrToday(patch["started_on"], "started_on", true)
		if err != nil {
			httpx.HandleErr(w, r, err)
			return
		}
		t.startedOn = *so
	}
	if _, ok := patch["status"]; ok {
		st := strVal(patch["status"])
		if st != "running" && st != "ended" {
			httpx.HandleErr(w, r, httpx.ErrValidation("status", "api.trials.status_invalid"))
			return
		}
		if st != t.status {
			t.status = st
			if st == "ended" {
				td := support.BaghdadToday()
				t.endedOn = &td
			} else {
				t.endedOn = nil
			}
		}
	}
	_, err = s.db.ExecContext(r.Context(), `
		UPDATE trial_teams SET name = ?, goal = ?, started_on = ?, status = ?, ended_on = ?, updated_at = ? WHERE id = ?
	`, t.name, t.goal, t.startedOn, t.status, t.endedOn, dbx.FormatDBTime(time.Now().UTC()), t.id)
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	updated, _ := s.loadTeamFor(r.Context(), u, id)
	httpx.Success(w, updated.toJSON())
}

func (s *Service) HandleAddMember(w http.ResponseWriter, r *http.Request) {
	u := httpx.UserFrom(r.Context())
	tid, err := httpx.URLInt64(r, "id")
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	t, err := s.loadTeamFor(r.Context(), u, tid)
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	var cnt int
	_ = s.db.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM trial_members WHERE team_id = ?`, t.id).Scan(&cnt)
	if cnt >= 50 {
		httpx.HandleErr(w, r, httpx.ErrValidation("name", "api.trials.members_limit", map[string]any{"max": 50}))
		return
	}
	input, err := httpx.DecodeMap(r)
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	var userID *int64
	var name, spec string
	var phone, email *string
	if rawUID, hasUID := input["user_id"]; hasUID && rawUID != nil {
		uid, okUID := toInt64Strict(rawUID)
		if !okUID || uid <= 0 {
			httpx.HandleErr(w, r, httpx.ErrValidation("user_id", "api.trials.user_invalid"))
			return
		}
		cand, _ := store.FindUserByID(r.Context(), s.db, "", uid)
		var dup int
		_ = s.db.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM trial_members WHERE team_id = ? AND user_id = ?`, t.id, uid).Scan(&dup)
		if cand != nil && dup > 0 {
			httpx.HandleErr(w, r, httpx.ErrValidation("user_id", "api.trials.user_already_member", map[string]any{"name": cand.Name}))
			return
		}
		if cand == nil || !cand.Active || cand.IsCEO() || cand.Role == "admin" || cand.ID == u.ID {
			httpx.HandleErr(w, r, httpx.ErrValidation("user_id", "api.trials.user_invalid"))
			return
		}
		userID = &cand.ID
		name = support.TruncateRunes(strings.TrimSpace(cand.Name), 120)
		if name == "" {
			name = "-"
		}
		spec = support.TruncateRunes(strings.TrimSpace(cand.Title), 80)
		if spec == "" {
			spec = "-"
		}
		if cand.Phone != nil {
			if p := strings.TrimSpace(*cand.Phone); p != "" {
				tr := support.TruncateRunes(p, 30)
				phone = &tr
			}
		}
		if em := strings.ToLower(strings.TrimSpace(cand.Email)); em != "" {
			email = &em
		}
	} else {
		name, err = checkMemberName(input["name"])
		if err != nil {
			httpx.HandleErr(w, r, err)
			return
		}
		spec, err = checkSpecialty(input["specialty"])
		if err != nil {
			httpx.HandleErr(w, r, err)
			return
		}
		phone, err = checkPhone(input)
		if err != nil {
			httpx.HandleErr(w, r, err)
			return
		}
		email, err = checkEmail(input)
		if err != nil {
			httpx.HandleErr(w, r, err)
			return
		}
	}
	joinedPtr, err := checkPastOrToday(input["joined_on"], "joined_on", false)
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	joinedOn := support.BaghdadToday()
	if joinedPtr != nil {
		joinedOn = *joinedPtr
	}
	nowStr := dbx.FormatDBTime(time.Now().UTC())
	res, err := s.db.ExecContext(r.Context(), `
		INSERT INTO trial_members (team_id, user_id, name, specialty, phone, email, joined_on, decision, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, 'pending', ?, ?)
	`, t.id, userID, name, spec, phone, email, joinedOn, nowStr, nowStr)
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	mid, _ := res.LastInsertId()
	m, _ := s.loadMemberFor(r.Context(), u, mid)
	httpx.Success(w, m.toJSON(), http.StatusCreated)
}

func (s *Service) HandleUpdateMember(w http.ResponseWriter, r *http.Request) {
	u := httpx.UserFrom(r.Context())
	mid, err := httpx.URLInt64(r, "id")
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	m, err := s.loadMemberFor(r.Context(), u, mid)
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	patch, err := httpx.DecodeMap(r)
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	if _, ok := patch["name"]; ok {
		nm, err := checkMemberName(patch["name"])
		if err != nil {
			httpx.HandleErr(w, r, err)
			return
		}
		m.name = nm
	}
	if _, ok := patch["specialty"]; ok {
		sp, err := checkSpecialty(patch["specialty"])
		if err != nil {
			httpx.HandleErr(w, r, err)
			return
		}
		m.specialty = sp
	}
	if _, ok := patch["phone"]; ok {
		ph, err := checkPhone(patch)
		if err != nil {
			httpx.HandleErr(w, r, err)
			return
		}
		m.phone = ph
	}
	if _, ok := patch["email"]; ok {
		em, err := checkEmail(patch)
		if err != nil {
			httpx.HandleErr(w, r, err)
			return
		}
		m.email = em
	}
	if j, ok := patch["joined_on"]; ok && j != nil && strVal(j) != "" {
		jp, err := checkPastOrToday(j, "joined_on", true)
		if err != nil {
			httpx.HandleErr(w, r, err)
			return
		}
		m.joinedOn = *jp
	}
	if _, ok := patch["decision"]; ok {
		dec := strVal(patch["decision"])
		if dec != "pending" && dec != "accepted" && dec != "rejected" {
			httpx.HandleErr(w, r, httpx.ErrValidation("decision", "api.trials.decision_invalid"))
			return
		}
		m.decision = dec
	}
	_, err = s.db.ExecContext(r.Context(), `
		UPDATE trial_members SET name = ?, specialty = ?, phone = ?, email = ?, joined_on = ?, decision = ?, updated_at = ? WHERE id = ?
	`, m.name, m.specialty, m.phone, m.email, m.joinedOn, m.decision, dbx.FormatDBTime(time.Now().UTC()), m.id)
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	updated, _ := s.loadMemberFor(r.Context(), u, mid)
	httpx.Success(w, updated.toJSON())
}

func (s *Service) HandleDeleteMember(w http.ResponseWriter, r *http.Request) {
	u := httpx.UserFrom(r.Context())
	mid, err := httpx.URLInt64(r, "id")
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	if _, err := s.loadMemberFor(r.Context(), u, mid); err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	err = s.db.Tx(r.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(r.Context(), `UPDATE trial_tasks SET member_id = NULL WHERE member_id = ?`, mid); err != nil {
			return err
		}
		_, _ = tx.ExecContext(r.Context(), `DELETE FROM trial_entries WHERE member_id = ?`, mid)
		_, err := tx.ExecContext(r.Context(), `DELETE FROM trial_members WHERE id = ?`, mid)
		return err
	})
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	httpx.Success(w, nil)
}

func (s *Service) HandleAddEntry(w http.ResponseWriter, r *http.Request) {
	u := httpx.UserFrom(r.Context())
	mid, err := httpx.URLInt64(r, "id")
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	if _, err := s.loadMemberFor(r.Context(), u, mid); err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	input, err := httpx.DecodeMap(r)
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	var scorePtr *int
	if sv, hasScore := input["score"]; hasScore && sv != nil && fmt.Sprint(sv) != "" {
		sc, ok := toIntStrict(sv)
		if !ok || sc < 1 || sc > 5 {
			httpx.HandleErr(w, r, httpx.ErrValidation("score", "api.trials.score_invalid"))
			return
		}
		scorePtr = &sc
	}
	var textPtr *string
	if tv, hasText := input["text"]; hasText && tv != nil {
		tr := strings.TrimSpace(strVal(tv))
		if support.RuneLen(tr) > 1000 {
			httpx.HandleErr(w, r, httpx.ErrValidation("text", "api.trials.text_max", map[string]any{"max": 1000}))
			return
		}
		if tr != "" {
			textPtr = &tr
		}
	}
	if scorePtr == nil && textPtr == nil {
		httpx.HandleErr(w, r, httpx.ErrValidation("text", "api.trials.entry_empty"))
		return
	}
	now := time.Now().UTC()
	nowStr := dbx.FormatDBTime(now)
	res, err := s.db.ExecContext(r.Context(), `INSERT INTO trial_entries (member_id, score, text, by_id, at) VALUES (?, ?, ?, ?, ?)`,
		mid, scorePtr, textPtr, u.ID, nowStr)
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	eid, _ := res.LastInsertId()
	e := entryRow{id: eid, memberID: mid, score: scorePtr, text: textPtr, byID: u.ID, at: &now}
	httpx.Success(w, e.toJSON(), http.StatusCreated)
}

func (s *Service) HandleDeleteEntry(w http.ResponseWriter, r *http.Request) {
	u := httpx.UserFrom(r.Context())
	if !canUseTrials(u) {
		httpx.HandleErr(w, r, httpx.ErrForbidden("api.trials.forbidden"))
		return
	}
	eid, err := httpx.URLInt64(r, "id")
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	var createdBy int64
	err = s.db.QueryRowContext(r.Context(), `
		SELECT tt.created_by
		FROM trial_entries te
		INNER JOIN trial_members tm ON tm.id = te.member_id
		INNER JOIN trial_teams tt ON tt.id = tm.team_id
		WHERE te.id = ?
	`, eid).Scan(&createdBy)
	if err == sql.ErrNoRows || (!u.IsCEO() && createdBy != u.ID) {
		httpx.HandleErr(w, r, httpx.ErrNotFound("api.trials.entry_not_found"))
		return
	}
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	_, _ = s.db.ExecContext(r.Context(), `DELETE FROM trial_entries WHERE id = ?`, eid)
	httpx.Success(w, nil)
}

func (s *Service) HandleAddTask(w http.ResponseWriter, r *http.Request) {
	u := httpx.UserFrom(r.Context())
	tid, err := httpx.URLInt64(r, "id")
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	t, err := s.loadTeamFor(r.Context(), u, tid)
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	var cnt int
	_ = s.db.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM trial_tasks WHERE team_id = ?`, t.id).Scan(&cnt)
	if cnt >= 200 {
		httpx.HandleErr(w, r, httpx.ErrValidation("title", "api.trials.tasks_limit", map[string]any{"max": 200}))
		return
	}
	input, err := httpx.DecodeMap(r)
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	title, err := checkTaskTitle(input["title"])
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	note, err := checkTaskNote(input["note"])
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	memberID, err := s.checkTaskMember(r.Context(), t.id, input["member_id"])
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	due, err := checkTaskDue(input["due"])
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	nowStr := dbx.FormatDBTime(time.Now().UTC())
	res, err := s.db.ExecContext(r.Context(), `
		INSERT INTO trial_tasks (team_id, title, note, member_id, due, status, done_at, created_by, created_at)
		VALUES (?, ?, ?, ?, ?, 'todo', NULL, ?, ?)
	`, t.id, title, note, memberID, due, u.ID, nowStr)
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	tkid, _ := res.LastInsertId()
	tk, _ := s.loadTaskFor(r.Context(), u, tkid)
	httpx.Success(w, tk.toJSON(), http.StatusCreated)
}

func (s *Service) HandleUpdateTask(w http.ResponseWriter, r *http.Request) {
	u := httpx.UserFrom(r.Context())
	tkid, err := httpx.URLInt64(r, "id")
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	tk, err := s.loadTaskFor(r.Context(), u, tkid)
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	patch, err := httpx.DecodeMap(r)
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	if _, ok := patch["title"]; ok {
		title, err := checkTaskTitle(patch["title"])
		if err != nil {
			httpx.HandleErr(w, r, err)
			return
		}
		tk.title = title
	}
	if _, ok := patch["note"]; ok {
		note, err := checkTaskNote(patch["note"])
		if err != nil {
			httpx.HandleErr(w, r, err)
			return
		}
		tk.note = note
	}
	if _, ok := patch["member_id"]; ok {
		mid, err := s.checkTaskMember(r.Context(), tk.teamID, patch["member_id"])
		if err != nil {
			httpx.HandleErr(w, r, err)
			return
		}
		tk.memberID = mid
	}
	if _, ok := patch["due"]; ok {
		due, err := checkTaskDue(patch["due"])
		if err != nil {
			httpx.HandleErr(w, r, err)
			return
		}
		tk.due = due
	}
	if _, ok := patch["status"]; ok {
		st := strVal(patch["status"])
		if st != "todo" && st != "doing" && st != "done" {
			httpx.HandleErr(w, r, httpx.ErrValidation("status", "api.trials.status_invalid"))
			return
		}
		if st != tk.status {
			tk.status = st
			if st == "done" {
				now := time.Now().UTC()
				tk.doneAt = &now
			} else {
				tk.doneAt = nil
			}
		}
	}
	var doneAtStr *string
	if tk.doneAt != nil {
		s := dbx.FormatDBTime(*tk.doneAt)
		doneAtStr = &s
	}
	_, err = s.db.ExecContext(r.Context(), `
		UPDATE trial_tasks SET title = ?, note = ?, member_id = ?, due = ?, status = ?, done_at = ? WHERE id = ?
	`, tk.title, tk.note, tk.memberID, tk.due, tk.status, doneAtStr, tk.id)
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	updated, _ := s.loadTaskFor(r.Context(), u, tk.id)
	httpx.Success(w, updated.toJSON())
}

func (s *Service) HandleDeleteTask(w http.ResponseWriter, r *http.Request) {
	u := httpx.UserFrom(r.Context())
	tkid, err := httpx.URLInt64(r, "id")
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	if _, err := s.loadTaskFor(r.Context(), u, tkid); err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	if _, err := s.db.ExecContext(r.Context(), `DELETE FROM trial_tasks WHERE id = ?`, tkid); err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	httpx.Success(w, nil)
}

func (s *Service) loadTeamFor(ctx context.Context, u *store.User, id int64) (teamRow, error) {
	if !canUseTrials(u) {
		return teamRow{}, httpx.ErrForbidden("api.trials.forbidden")
	}
	row := s.db.QueryRowContext(ctx, `SELECT id, name, goal, started_on, status, ended_on, created_by, created_at FROM trial_teams WHERE id = ?`, id)
	t, err := scanTeam(row)
	if err != nil || (!u.IsCEO() && t.createdBy != u.ID) {
		return teamRow{}, httpx.ErrNotFound("api.trials.not_found")
	}
	return t, nil
}

func (s *Service) loadMemberFor(ctx context.Context, u *store.User, mid int64) (memberRow, error) {
	if !canUseTrials(u) {
		return memberRow{}, httpx.ErrForbidden("api.trials.forbidden")
	}
	var m memberRow
	var uid sql.NullInt64
	var ph, em sql.NullString
	var jRaw, crRaw any
	var createdBy int64
	err := s.db.QueryRowContext(ctx, `
		SELECT tm.id, tm.team_id, tm.user_id, tm.name, tm.specialty, tm.phone, tm.email, tm.joined_on, tm.decision, tm.created_at, tt.created_by
		FROM trial_members tm
		INNER JOIN trial_teams tt ON tt.id = tm.team_id
		WHERE tm.id = ?
	`, mid).Scan(&m.id, &m.teamID, &uid, &m.name, &m.specialty, &ph, &em, &jRaw, &m.decision, &crRaw, &createdBy)
	if err != nil || (!u.IsCEO() && createdBy != u.ID) {
		return m, httpx.ErrNotFound("api.trials.member_not_found")
	}
	if uid.Valid && uid.Int64 > 0 {
		v := uid.Int64
		m.userID = &v
	}
	if ph.Valid && ph.String != "" {
		v := ph.String
		m.phone = &v
	}
	if em.Valid && em.String != "" {
		v := em.String
		m.email = &v
	}
	if jp := dbx.ParseDateOnly(jRaw); jp != nil {
		m.joinedOn = *jp
	}
	m.createdAt = dbx.ParseTime(crRaw)
	return m, nil
}

func (s *Service) loadTaskFor(ctx context.Context, u *store.User, tkid int64) (trialTaskRow, error) {
	if !canUseTrials(u) {
		return trialTaskRow{}, httpx.ErrForbidden("api.trials.forbidden")
	}
	var tk trialTaskRow
	var note sql.NullString
	var mid sql.NullInt64
	var dueRaw, doneRaw, crRaw any
	var createdBy int64
	err := s.db.QueryRowContext(ctx, `
		SELECT ttk.id, ttk.team_id, ttk.title, ttk.note, ttk.member_id, ttk.due, ttk.status, ttk.done_at, ttk.created_by, ttk.created_at, tt.created_by
		FROM trial_tasks ttk
		INNER JOIN trial_teams tt ON tt.id = ttk.team_id
		WHERE ttk.id = ?
	`, tkid).Scan(&tk.id, &tk.teamID, &tk.title, &note, &mid, &dueRaw, &tk.status, &doneRaw, &tk.createdBy, &crRaw, &createdBy)
	if err != nil || (!u.IsCEO() && createdBy != u.ID) {
		return tk, httpx.ErrNotFound("api.trials.task_not_found")
	}
	if note.Valid && note.String != "" {
		v := note.String
		tk.note = &v
	}
	if mid.Valid && mid.Int64 > 0 {
		v := mid.Int64
		tk.memberID = &v
	}
	tk.due = dbx.ParseDateOnly(dueRaw)
	tk.doneAt = dbx.ParseTime(doneRaw)
	tk.createdAt = dbx.ParseTime(crRaw)
	return tk, nil
}

func (s *Service) loadOpenTaskCounts(ctx context.Context, teamIDs []int64) map[int64]int {
	out := map[int64]int{}
	if len(teamIDs) == 0 {
		return out
	}
	ph, args := dbx.InInt64(teamIDs)
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT team_id, COUNT(*) FROM trial_tasks WHERE team_id IN (%s) AND status != 'done' GROUP BY team_id
	`, ph), args...)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var tid int64
		var cnt int
		if rows.Scan(&tid, &cnt) == nil {
			out[tid] = cnt
		}
	}
	return out
}

func (s *Service) loadTasksForTeam(ctx context.Context, teamID int64) []trialTaskRow {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, team_id, title, note, member_id, due, status, done_at, created_by, created_at
		FROM trial_tasks WHERE team_id = ?
	`, teamID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var list []trialTaskRow
	for rows.Next() {
		var tk trialTaskRow
		var note sql.NullString
		var mid sql.NullInt64
		var dueRaw, doneRaw, crRaw any
		if rows.Scan(&tk.id, &tk.teamID, &tk.title, &note, &mid, &dueRaw, &tk.status, &doneRaw, &tk.createdBy, &crRaw) == nil {
			if note.Valid && note.String != "" {
				v := note.String
				tk.note = &v
			}
			if mid.Valid && mid.Int64 > 0 {
				v := mid.Int64
				tk.memberID = &v
			}
			tk.due = dbx.ParseDateOnly(dueRaw)
			tk.doneAt = dbx.ParseTime(doneRaw)
			tk.createdAt = dbx.ParseTime(crRaw)
			list = append(list, tk)
		}
	}
	rank := map[string]int{"doing": 0, "todo": 1, "done": 2}
	sort.SliceStable(list, func(i, j int) bool {
		ri, rj := rank[list[i].status], rank[list[j].status]
		if ri != rj {
			return ri < rj
		}
		di, dj := "9999-99-99", "9999-99-99"
		if list[i].due != nil && *list[i].due != "" {
			di = *list[i].due
		}
		if list[j].due != nil && *list[j].due != "" {
			dj = *list[j].due
		}
		if di != dj {
			return di < dj
		}
		var ti, tj int64
		if list[i].createdAt != nil {
			ti = list[i].createdAt.UnixNano()
		}
		if list[j].createdAt != nil {
			tj = list[j].createdAt.UnixNano()
		}
		if ti != tj {
			return ti > tj
		}
		return list[i].id > list[j].id
	})
	return list
}

func checkTaskTitle(raw any) (string, error) {
	title := strings.TrimSpace(strVal(raw))
	if title == "" {
		return "", httpx.ErrValidation("title", "api.trials.task_title_required")
	}
	if support.RuneLen(title) > 200 {
		return "", httpx.ErrValidation("title", "api.trials.task_title_max", map[string]any{"max": 200})
	}
	return title, nil
}

func checkTaskNote(raw any) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	tr := strings.TrimSpace(strVal(raw))
	if support.RuneLen(tr) > 1000 {
		return nil, httpx.ErrValidation("note", "api.trials.task_note_max", map[string]any{"max": 1000})
	}
	if tr == "" {
		return nil, nil
	}
	return &tr, nil
}

func (s *Service) checkTaskMember(ctx context.Context, teamID int64, raw any) (*int64, error) {
	if raw == nil {
		return nil, nil
	}
	mid, ok := toInt64Strict(raw)
	if !ok || mid <= 0 {
		return nil, httpx.ErrValidation("member_id", "api.trials.task_member_invalid")
	}
	var cnt int
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM trial_members WHERE id = ? AND team_id = ?`, mid, teamID).Scan(&cnt)
	if cnt == 0 {
		return nil, httpx.ErrValidation("member_id", "api.trials.task_member_invalid")
	}
	return &mid, nil
}

func checkTaskDue(raw any) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	str, ok := raw.(string)
	if !ok {
		return nil, httpx.ErrValidation("due", "api.trials.task_due_invalid")
	}
	val := strings.TrimSpace(str)
	if val == "" {
		return nil, nil
	}
	if !support.IsRealDay(val) {
		return nil, httpx.ErrValidation("due", "api.trials.task_due_invalid")
	}
	return &val, nil
}

func (s *Service) loadMembersAndEntries(ctx context.Context, teamIDs []int64) (map[int64][]memberRow, map[int64][]entryRow) {
	mByT := map[int64][]memberRow{}
	eByM := map[int64][]entryRow{}
	ph, args := dbx.InInt64(teamIDs)
	mRows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT id, team_id, user_id, name, specialty, phone, email, joined_on, decision, created_at
		FROM trial_members WHERE team_id IN (%s) ORDER BY id ASC
	`, ph), args...)
	var mIDs []int64
	if err == nil {
		for mRows.Next() {
			var m memberRow
			var uid sql.NullInt64
			var phStr, emStr sql.NullString
			var jRaw, crRaw any
			if mRows.Scan(&m.id, &m.teamID, &uid, &m.name, &m.specialty, &phStr, &emStr, &jRaw, &m.decision, &crRaw) == nil {
				if uid.Valid && uid.Int64 > 0 {
					v := uid.Int64
					m.userID = &v
				}
				if phStr.Valid && phStr.String != "" {
					v := phStr.String
					m.phone = &v
				}
				if emStr.Valid && emStr.String != "" {
					v := emStr.String
					m.email = &v
				}
				if jp := dbx.ParseDateOnly(jRaw); jp != nil {
					m.joinedOn = *jp
				}
				m.createdAt = dbx.ParseTime(crRaw)
				mByT[m.teamID] = append(mByT[m.teamID], m)
				mIDs = append(mIDs, m.id)
			}
		}
		_ = mRows.Close()
	}
	if len(mIDs) > 0 {
		mph, margs := dbx.InInt64(mIDs)
		eRows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
			SELECT id, member_id, score, text, by_id, at
			FROM trial_entries WHERE member_id IN (%s) ORDER BY at DESC, id DESC
		`, mph), margs...)
		if err == nil {
			for eRows.Next() {
				var e entryRow
				var sc sql.NullInt64
				var tx sql.NullString
				var atRaw any
				if eRows.Scan(&e.id, &e.memberID, &sc, &tx, &e.byID, &atRaw) == nil {
					if sc.Valid {
						v := int(sc.Int64)
						e.score = &v
					}
					if tx.Valid && tx.String != "" {
						v := tx.String
						e.text = &v
					}
					e.at = dbx.ParseTime(atRaw)
					eByM[e.memberID] = append(eByM[e.memberID], e)
				}
			}
			_ = eRows.Close()
		}
	}
	return mByT, eByM
}

type scanner interface{ Scan(dest ...any) error }

func scanTeam(sc scanner) (teamRow, error) {
	var t teamRow
	var goal sql.NullString
	var sRaw, eRaw, crRaw any
	if err := sc.Scan(&t.id, &t.name, &goal, &sRaw, &t.status, &eRaw, &t.createdBy, &crRaw); err != nil {
		return t, err
	}
	if goal.Valid && goal.String != "" {
		v := goal.String
		t.goal = &v
	}
	if sp := dbx.ParseDateOnly(sRaw); sp != nil {
		t.startedOn = *sp
	}
	t.endedOn = dbx.ParseDateOnly(eRaw)
	t.createdAt = dbx.ParseTime(crRaw)
	return t, nil
}

func checkTeamName(raw any) (string, error) {
	nm := strings.TrimSpace(strVal(raw))
	if nm == "" {
		return "", httpx.ErrValidation("name", "api.trials.name_required")
	}
	if support.RuneLen(nm) > 80 {
		return "", httpx.ErrValidation("name", "api.trials.name_max", map[string]any{"max": 80})
	}
	return nm, nil
}

func checkGoal(input map[string]any) (*string, error) {
	v, ok := input["goal"]
	if !ok || v == nil {
		return nil, nil
	}
	tr := strings.TrimSpace(strVal(v))
	if support.RuneLen(tr) > 500 {
		return nil, httpx.ErrValidation("goal", "api.trials.goal_max", map[string]any{"max": 500})
	}
	if tr == "" {
		return nil, nil
	}
	return &tr, nil
}

func checkMemberName(raw any) (string, error) {
	nm := strings.TrimSpace(strVal(raw))
	if nm == "" {
		return "", httpx.ErrValidation("name", "api.trials.member_name_required")
	}
	if support.RuneLen(nm) > 120 {
		return "", httpx.ErrValidation("name", "api.trials.member_name_max", map[string]any{"max": 120})
	}
	return nm, nil
}

func checkSpecialty(raw any) (string, error) {
	sp := strings.TrimSpace(strVal(raw))
	if sp == "" {
		return "", httpx.ErrValidation("specialty", "api.trials.specialty_required")
	}
	if support.RuneLen(sp) > 80 {
		return "", httpx.ErrValidation("specialty", "api.trials.specialty_max", map[string]any{"max": 80})
	}
	return sp, nil
}

func checkPhone(input map[string]any) (*string, error) {
	v, ok := input["phone"]
	if !ok || v == nil {
		return nil, nil
	}
	tr := strings.TrimSpace(strVal(v))
	if tr == "" {
		return nil, nil
	}
	if support.RuneLen(tr) > 30 {
		return nil, httpx.ErrValidation("phone", "api.trials.phone_max", map[string]any{"max": 30})
	}
	return &tr, nil
}

func checkEmail(input map[string]any) (*string, error) {
	v, ok := input["email"]
	if !ok || v == nil {
		return nil, nil
	}
	tr := strings.ToLower(strings.TrimSpace(strVal(v)))
	if tr == "" {
		return nil, nil
	}
	addr, err := mail.ParseAddress(tr)
	if err != nil || addr.Address != tr {
		return nil, httpx.ErrValidation("email", "api.trials.email_invalid")
	}
	return &tr, nil
}

func checkPastOrToday(raw any, field string, required bool) (*string, error) {
	val := strings.TrimSpace(strVal(raw))
	if val == "" {
		if required {
			return nil, httpx.ErrValidation(field, "api.trials.day_invalid")
		}
		return nil, nil
	}
	if !support.IsRealDay(val) || val > support.BaghdadToday() {
		return nil, httpx.ErrValidation(field, "api.trials.day_invalid")
	}
	return &val, nil
}

func strVal(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func toIntStrict(v any) (int, bool) {
	n, ok := toInt64Strict(v)
	return int(n), ok
}

func toInt64Strict(v any) (int64, bool) {
	switch t := v.(type) {
	case int:
		return int64(t), true
	case int64:
		return t, true
	case float64:
		if float64(int64(t)) == t {
			return int64(t), true
		}
	case json.Number:
		if n, err := t.Int64(); err == nil {
			return n, true
		}
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(t), 10, 64); err == nil {
			return n, true
		}
	}
	return 0, false
}
