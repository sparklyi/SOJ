package contest

import "github.com/gin-gonic/gin"

type Module struct {
	handler *Handler
}

func NewModule(service *Service) *Module {
	return &Module{handler: NewHandler(service)}
}

func (m *Module) RegisterRoutes(group *gin.RouterGroup) {
	contests := group.Group("/contests")
	contests.POST("", m.handler.createContest)
	contests.GET("", m.handler.listContests)
	contests.GET("/cursor", m.handler.listContestsByCursor)
	contests.GET("/:id", m.handler.getContest)
	contests.PATCH("/:id", m.handler.updateContest)
	contests.DELETE("/:id", m.handler.deleteContest)
	contests.POST("/:id/registrations", m.handler.register)
	contests.DELETE("/:id/registrations", m.handler.cancelRegistration)
	contests.GET("/:id/scoreboard", m.handler.scoreboard)
	contests.GET("/:id/roles", m.handler.listRoles)
	contests.POST("/:id/roles", m.handler.grantRole)
	contests.DELETE("/:id/roles/:role/users/:user_id", m.handler.revokeRole)
}
