package main

import (
	"database/sql"
	"errors"
	"net/http"
)

func (a *App) keepAliveManager() *siteKeepAliveManager {
	if a == nil {
		return nil
	}
	a.keepAliveOnce.Do(func() {
		if a.keepAlive == nil {
			a.keepAlive = newSiteKeepAliveManager(a.db, a.pm)
		}
		if a.pm != nil && a.pm.keepAlive == nil {
			a.pm.keepAlive = a.keepAlive
		}
	})
	return a.keepAlive
}

// GET /api/keepalive
func (a *App) handleKeepAliveList(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	mgr := a.keepAliveManager()
	items, err := mgr.listSiteStatuses()
	if err != nil {
		a.jsonErr(w, http.StatusInternalServerError, "读取保活状态失败")
		return
	}
	a.jsonOK(w, items)
}

// POST /api/keepalive/run-all
func (a *App) handleKeepAliveRunAll(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	mgr := a.keepAliveManager()
	started, skipped := mgr.triggerAllEnabled()
	a.jsonOK(w, map[string]any{
		"started": started,
		"skipped": skipped,
	})
}

// /api/sites/{id}/keepalive[, /run, /stop]
func (a *App) handleSiteKeepAlive(w http.ResponseWriter, r *http.Request, siteID int64, sub string) {
	w.Header().Set("Cache-Control", "no-store")
	mgr := a.keepAliveManager()

	switch sub {
	case "":
		switch r.Method {
		case http.MethodGet:
			status, err := mgr.getSiteStatus(siteID)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					a.jsonErr(w, http.StatusNotFound, "site not found")
				} else {
					a.jsonErr(w, http.StatusInternalServerError, "读取保活配置失败")
				}
				return
			}
			a.jsonOK(w, status)
		case http.MethodPut:
			var req SiteKeepAliveInput
			if err := decodeJSONBody(w, r, &req); err != nil {
				a.jsonErr(w, http.StatusBadRequest, "请求参数格式无效")
				return
			}
			status, err := mgr.saveSiteConfig(siteID, req)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					a.jsonErr(w, http.StatusNotFound, "site not found")
				} else {
					a.jsonErr(w, http.StatusBadRequest, err.Error())
				}
				return
			}
			a.jsonOK(w, status)
		default:
			a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	case "run":
		if r.Method != http.MethodPost {
			a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if err := mgr.triggerSite(siteID, true); err != nil {
			a.jsonErr(w, http.StatusBadRequest, err.Error())
			return
		}
		status, _ := mgr.getSiteStatus(siteID)
		a.jsonOK(w, status)
	case "stop":
		if r.Method != http.MethodPost {
			a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		stopped := mgr.stopSite(siteID)
		status, _ := mgr.getSiteStatus(siteID)
		a.jsonOK(w, map[string]any{
			"stopped": stopped,
			"status":  status,
		})
	default:
		a.jsonErr(w, http.StatusNotFound, "not found")
	}
}
