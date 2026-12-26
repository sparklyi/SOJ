package contest

import (
	"net/http"
	"testing"

	"SOJ/internal/auth"
	"SOJ/internal/problem"

	"github.com/gin-gonic/gin"
)

// Exercise the actual problem routes with the contest admission policy. An
// invitation grants a seat, not early, unrelated or indefinite problem access.
func TestPostgresContestWorkspaceRead(t *testing.T) {
	pool := contestTestPool(t)
	contestExec(t, pool, `
		INSERT INTO contests(owner_user_id,title,visibility,status,start_at,freeze_at,end_at)
		SELECT 1,'Event '||n,0,1,now()+interval '1 hour',now()+interval '2 hours',now()+interval '3 hours'
		FROM generate_series(1,2) n;
		INSERT INTO problems(owner_user_id,title,visibility,status,content)
		VALUES (1,'Hidden',2,3,'Only for contestants'),(1,'Other',2,3,'Another contest');
		INSERT INTO contest_problems(contest_id,problem_id,label,display_order)
		VALUES (1,1,'A',1),(2,2,'A',1);
		INSERT INTO contest_participants(contest_id,user_id,display_name) VALUES (1,2,'Registered'),(2,2,'Registered');`)
	contests := postgresContestService(pool, nil)
	repo := problem.NewPostgresRepository(pool)
	svc := problem.NewService(problem.NewProblemReader(repo, nil, contests), problem.NewProblemAuthoring(repo, nil), problem.NewProblemCheckService(repo, nil))
	actor := auth.Actor{UserID: 2}
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set("actor", actor) })
	problem.NewModule(svc).RegisterRoutes(router.Group("/api"))
	check := func(query string, want int) {
		t.Helper()
		for _, path := range []string{"/api/problems/1", "/api/problems/1/statement"} {
			var data map[string]any
			requestJSON(t, router, http.MethodGet, path+query, "", want, &data)
			if want != http.StatusOK {
				if len(data) != 0 {
					t.Fatal("rejected workspace read returned problem data")
				}
				continue
			}
			if path == "/api/problems/1" && data["title"] != "Hidden" || path == "/api/problems/1/statement" && data["content"] != "Only for contestants" {
				t.Fatal("workspace response is missing the requested problem")
			}
		}
	}

	const inContest = "?contest_id=1"
	for _, invalid := range []string{"?contest_id=", "?contest_id=0", "?contest_id=-1", "?contest_id=x", "?contest_id=1&contest_id=2"} {
		check(invalid, http.StatusBadRequest)
	}
	check(inContest, http.StatusForbidden)
	contestExec(t, pool, `UPDATE contests SET start_at=now()-interval '1 hour'`)
	check("", http.StatusNotFound)
	check(inContest, http.StatusOK)
	check("?contest_id=2", http.StatusNotFound)
	actor.UserID = 3
	check(inContest, http.StatusForbidden)
	actor.UserID = 0
	check(inContest, http.StatusUnauthorized)
	actor.UserID = 2
	contestExec(t, pool, `UPDATE problems SET status=0 WHERE id=1`)
	check(inContest, http.StatusNotFound)
	contestExec(t, pool, `UPDATE problems SET visibility=0,status=3 WHERE id=1`)
	check(inContest, http.StatusNotFound)
	contestExec(t, pool, `UPDATE problems SET visibility=2,deleted_at=now() WHERE id=1`)
	check(inContest, http.StatusNotFound)
	contestExec(t, pool, `UPDATE problems SET deleted_at=NULL WHERE id=1;
		UPDATE contests SET end_at=now(),freeze_at=now() WHERE id=1`)
	check(inContest, http.StatusForbidden)
}
