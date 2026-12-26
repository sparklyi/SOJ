package submission

import (
	"SOJ/internal/auth"

	"github.com/gin-gonic/gin"
)

func int64Ptr(value int64) *int64 { return &value }

// actorAuthMiddleware injects the actor normally resolved by middleware.
func actorAuthMiddleware(actor auth.Actor) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Set("actor", actor)
		c.Next()
	}
}
