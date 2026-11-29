package search

import (
	"database/sql"
	"net/http"
	"sort"
	"strings"

	"followapi/internal/access"
	"followapi/internal/dbx"
	"followapi/internal/httpx"
	"followapi/internal/store"
	"followapi/internal/support"
)

const (
	eachLimit = 8
	minLen    = 2
	maxLen    = 80
)

type Service struct {
	db *dbx.DB
}

func New(db *dbx.DB) *Service {
	return &Service{db: db}
}

type rankedHit struct {
	score int
	item  map[string]any
}

func (s *Service) HandleSearch(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := httpx.UserFrom(ctx)
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	qLen := support.RuneLen(q)
	if qLen < minLen {
		httpx.HandleErr(w, r, httpx.ErrValidation("q", "api.search.q_min"))
		return
	}
	if qLen > maxLen {
		httpx.HandleErr(w, r, httpx.ErrValidation("q", "api.search.q_max"))
		return
	}
	needle := support.NormalizeSearch(q)

	projects, err := access.LoadAllProjects(ctx, s.db)
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	visibleProjs := map[int64]*access.Project{}
	hits := []map[string]any{}
	var projHits []rankedHit
	for _, p := range projects {
		if !access.CanSeeProject(u, p) {
			continue
		}
		visibleProjs[p.ID] = p
		if sc := matchScore(needle, p.Code, p.Name, derefStr(p.NameEn)); sc >= 0 {
			item := map[string]any{
				"kind":  "project",
				"id":    p.ID,
				"title": p.Name,
				"code":  p.Code,
			}
			if p.NameEn != nil && *p.NameEn != "" {
				item["title_en"] = *p.NameEn
			}
			projHits = append(projHits, rankedHit{score: sc, item: item})
		}
	}
	hits = append(hits, takeTopHits(projHits, eachLimit)...)

	// Search tasks across visible projects
	if len(visibleProjs) > 0 {
		rows, err := s.db.QueryContext(ctx, `SELECT id, project_id, code, title FROM tasks ORDER BY id DESC`)
		if err == nil {
			var taskHits []rankedHit
			for rows.Next() {
				var id, pid int64
				var code, title string
				if rows.Scan(&id, &pid, &code, &title) != nil {
					continue
				}
				p, ok := visibleProjs[pid]
				if !ok {
					continue
				}
				if sc := matchScore(needle, code, title); sc >= 0 {
					item := map[string]any{
						"kind":    "task",
						"id":      id,
						"title":   title,
						"code":    code,
						"context": p.Name,
					}
					if p.NameEn != nil && *p.NameEn != "" {
						item["context_en"] = *p.NameEn
					}
					taskHits = append(taskHits, rankedHit{score: sc, item: item})
				}
			}
			_ = rows.Close()
			hits = append(hits, takeTopHits(taskHits, eachLimit)...)
		}
	}

	// Search bugs across visible projects
	if len(visibleProjs) > 0 {
		rows, err := s.db.QueryContext(ctx, `SELECT id, project_id, code, title FROM bugs ORDER BY id DESC`)
		if err == nil {
			var bugHits []rankedHit
			for rows.Next() {
				var id, pid int64
				var code, title string
				if rows.Scan(&id, &pid, &code, &title) != nil {
					continue
				}
				p, ok := visibleProjs[pid]
				if !ok {
					continue
				}
				if sc := matchScore(needle, code, title); sc >= 0 {
					item := map[string]any{
						"kind":    "bug",
						"id":      id,
						"title":   title,
						"code":    code,
						"context": p.Name,
					}
					if p.NameEn != nil && *p.NameEn != "" {
						item["context_en"] = *p.NameEn
					}
					bugHits = append(bugHits, rankedHit{score: sc, item: item})
				}
			}
			_ = rows.Close()
			hits = append(hits, takeTopHits(bugHits, eachLimit)...)
		}
	}

	// Search announcements
	arows, err := s.db.QueryContext(ctx, `SELECT id, title, body FROM announcements ORDER BY important DESC, id DESC`)
	if err == nil {
		var annHits []rankedHit
		for arows.Next() {
			var id int64
			var title, body string
			if arows.Scan(&id, &title, &body) != nil {
				continue
			}
			if sc := matchScore(needle, title, body); sc >= 0 {
				annHits = append(annHits, rankedHit{
					score: sc,
					item: map[string]any{
						"kind":  "announcement",
						"id":    id,
						"title": title,
					},
				})
			}
		}
		_ = arows.Close()
		hits = append(hits, takeTopHits(annHits, eachLimit)...)
	}

	// Search active users and index users by ID for team leader lookup
	usersByID := map[int64]*store.User{}
	users, err := store.LoadAllUsers(ctx, s.db, "")
	if err == nil {
		var peopleHits []rankedHit
		for _, cand := range users {
			usersByID[cand.ID] = cand
			if !cand.Active {
				continue
			}
			if sc := matchScore(needle, cand.Name, derefStr(cand.NameEn), cand.Email, cand.Title); sc >= 0 {
				item := map[string]any{
					"kind":  "person",
					"id":    cand.ID,
					"title": cand.Name,
					"role":  cand.Role,
				}
				if cand.NameEn != nil && *cand.NameEn != "" {
					item["title_en"] = *cand.NameEn
				}
				if cand.Title != "" {
					item["context"] = cand.Title
				}
				if cand.TeamID != nil {
					item["team_id"] = *cand.TeamID
				}
				peopleHits = append(peopleHits, rankedHit{score: sc, item: item})
			}
		}
		hits = append(hits, takeTopHits(peopleHits, eachLimit)...)
	}

	// Search teams visible to the caller
	trows, err := s.db.QueryContext(ctx, `SELECT id, name, name_en, lead_id FROM teams ORDER BY id ASC`)
	if err == nil {
		var teamHits []rankedHit
		for trows.Next() {
			var tid int64
			var name string
			var nameEn sql.NullString
			var leadID sql.NullInt64
			if trows.Scan(&tid, &name, &nameEn, &leadID) != nil {
				continue
			}
			if !access.CanSeeTeam(u, tid) {
				continue
			}
			if sc := matchScore(needle, name, nameEn.String); sc >= 0 {
				item := map[string]any{
					"kind":  "team",
					"id":    tid,
					"title": name,
				}
				if nameEn.Valid && nameEn.String != "" {
					item["title_en"] = nameEn.String
				}
				if leadID.Valid {
					if leader := usersByID[leadID.Int64]; leader != nil {
						item["context"] = leader.Name
						if leader.NameEn != nil && *leader.NameEn != "" {
							item["context_en"] = *leader.NameEn
						}
					}
				}
				teamHits = append(teamHits, rankedHit{score: sc, item: item})
			}
		}
		_ = trows.Close()
		hits = append(hits, takeTopHits(teamHits, eachLimit)...)
	}

	httpx.Success(w, map[string]any{
		"q":    q,
		"hits": hits,
	})
}

func matchScore(needle string, fields ...string) int {
	if needle == "" {
		return 0
	}
	best := -1
	for _, f := range fields {
		if f == "" {
			continue
		}
		nf := support.NormalizeSearch(f)
		switch {
		case nf == needle:
			return 0
		case strings.HasPrefix(nf, needle):
			if best == -1 || best > 1 {
				best = 1
			}
		case strings.Contains(nf, needle):
			if best == -1 {
				best = 2
			}
		}
	}
	return best
}

func takeTopHits(list []rankedHit, limit int) []map[string]any {
	sort.SliceStable(list, func(i, j int) bool {
		return list[i].score < list[j].score
	})
	if len(list) > limit {
		list = list[:limit]
	}
	out := make([]map[string]any, len(list))
	for i, rh := range list {
		out[i] = rh.item
	}
	return out
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
