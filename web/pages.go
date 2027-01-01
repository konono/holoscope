package main

import (
	"net/http"

	"github.com/labstack/echo/v5"
)

type legalPage struct {
	page
	// Contact は問い合わせ先の URL。空なら、招待した運営者への連絡を案内する
	Contact string
}

func (s *Server) terms(c *echo.Context) error {
	return c.Render(http.StatusOK, "terms.html", legalPage{page{Title: "利用規約"}, s.config.ContactURL})
}

func (s *Server) policy(c *echo.Context) error {
	return c.Render(http.StatusOK, "policy.html", legalPage{page{Title: "プライバシーポリシー"}, s.config.ContactURL})
}
