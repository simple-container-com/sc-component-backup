// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/simple-container-com/sc-component-backup/service/internal/api"
)

// apiHandlers is one handler per authenticated route. mountAPI owns the
// route table and, with it, the op each route requires.
type apiHandlers struct {
	Register      http.Handler
	SchedulerTick http.Handler
	RunComplete   http.Handler

	TenantsList     http.Handler
	TenantsDelete   http.Handler
	BackupsList     http.Handler
	BackupNow       http.Handler
	Restore         http.Handler
	RestoreStatus   http.Handler
	Meta            http.Handler
	Overview        http.Handler
	Project         http.Handler
	ProjectRuns     http.Handler
	CreateProject   http.Handler
	UpdateProject   http.Handler
	DeleteProject   http.Handler
	SetSecret       http.Handler
	ProjectStats    http.Handler
	ObjectStats     http.Handler
	ObjectHistory   http.Handler
	TestConnection  http.Handler
	Cancel          http.Handler
	Archives        http.Handler
	Prune           http.Handler
	Download        http.Handler
	DismissOne      http.Handler
	DismissAll      http.Handler
	Settings        http.Handler
	TestNotify      http.Handler
	TelegramCheck   http.Handler
	TelegramSave    http.Handler
	TelegramDisable http.Handler
}

// mountAPI mounts every JWT-authenticated route with the op it requires.
//
// Every consumer stack holds a valid register token (BACKUP_TOKEN) and
// every Fargate worker a valid worker token, so signature validity alone
// would let any tenant list, dump, restore or delete every other tenant.
// Machine routes accept exactly their own op; everything else is
// operator-only (the SPA session or an operator-minted bearer).
func mountAPI(router chi.Router, keys api.SigningKeys, h apiHandlers) {
	router.Group(func(r chi.Router) {
		r.Use(api.RedactSecrets)
		r.Use(api.KeyedJWTMiddleware(keys))

		r.With(api.RequireOp(api.OpRegister)).Post("/api/v1/tenants/register", h.Register.ServeHTTP)
		r.With(api.RequireOp(api.OpScheduler, api.OpOperator)).Post("/api/v1/scheduler/tick", h.SchedulerTick.ServeHTTP)
		r.With(api.RequireOp(api.OpWorker)).Post("/api/v1/internal/runs/{id}/complete", h.RunComplete.ServeHTTP)
		// Operator hard delete, or a consumer's own deregistration; see
		// api.TenantsDeleteByOp.
		r.With(api.RequireOp(api.OpOperator, api.OpDeregister)).Delete("/api/v1/tenants/{name}", h.TenantsDelete.ServeHTTP)

		r.Group(func(r chi.Router) {
			r.Use(api.RequireOp(api.OpOperator))

			r.Get("/api/v1/tenants", h.TenantsList.ServeHTTP)
			r.Get("/api/v1/backups", h.BackupsList.ServeHTTP)
			r.Post("/api/v1/tenants/{stack}/backup-now", h.BackupNow.ServeHTTP)
			r.Post("/api/v1/tenants/{stack}/restore", h.Restore.ServeHTTP)
			r.Get("/api/v1/restores/{id}", h.RestoreStatus.ServeHTTP)

			r.Get("/api/v1/meta", h.Meta.ServeHTTP)
			r.Get("/api/v1/overview", h.Overview.ServeHTTP)
			r.Get("/api/v1/projects/{name}", h.Project.ServeHTTP)
			r.Get("/api/v1/projects/{name}/runs", h.ProjectRuns.ServeHTTP)
			r.Post("/api/v1/projects", h.CreateProject.ServeHTTP)
			r.Put("/api/v1/projects/{name}", h.UpdateProject.ServeHTTP)
			r.Delete("/api/v1/projects/{name}", h.DeleteProject.ServeHTTP)
			r.Put("/api/v1/projects/{name}/secret", h.SetSecret.ServeHTTP)
			r.Get("/api/v1/projects/{name}/stats", h.ProjectStats.ServeHTTP)
			r.Get("/api/v1/projects/{name}/stats/objects", h.ObjectStats.ServeHTTP)
			r.Get("/api/v1/projects/{name}/stats/object-history", h.ObjectHistory.ServeHTTP)
			r.Post("/api/v1/test-connection", h.TestConnection.ServeHTTP)
			r.Post("/api/v1/projects/{name}/cancel", h.Cancel.ServeHTTP)
			r.Get("/api/v1/projects/{name}/archives", h.Archives.ServeHTTP)
			r.Post("/api/v1/projects/{name}/prune", h.Prune.ServeHTTP)
			r.Get("/api/v1/download", h.Download.ServeHTTP)
			r.Post("/api/v1/alerts/{id}/dismiss", h.DismissOne.ServeHTTP)
			r.Post("/api/v1/alerts/dismiss-all", h.DismissAll.ServeHTTP)
			r.Get("/api/v1/settings", h.Settings.ServeHTTP)
			r.Post("/api/v1/settings/test-notify", h.TestNotify.ServeHTTP)
			r.Post("/api/v1/settings/telegram/check", h.TelegramCheck.ServeHTTP)
			r.Put("/api/v1/settings/telegram", h.TelegramSave.ServeHTTP)
			r.Delete("/api/v1/settings/telegram", h.TelegramDisable.ServeHTTP)
		})
	})
}
