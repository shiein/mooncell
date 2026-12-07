package etl

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"mooncell/console/internal/etl/conn"
	"mooncell/console/internal/etl/sqltext"
	"mooncell/console/internal/etl/store"
)

var errETLAccess = errors.New("数据集成授权不足")

type runActor struct {
	user  string
	admin bool
}

func (s *Service) authorizeRun(actor *runActor, run store.Run) error {
	if actor == nil {
		return nil
	}
	admin := actor.admin
	if s.userRole != nil {
		role, err := s.userRole(actor.user)
		if err != nil {
			return err
		}
		if role == "" {
			return fmt.Errorf("%w：运行用户不存在", errETLAccess)
		}
		admin = role == "admin"
	}
	if admin {
		return nil
	}
	var refs map[string]runRef
	if len(run.Refs) != 0 {
		if err := json.Unmarshal(run.Refs, &refs); err != nil {
			return fmt.Errorf("%w：运行引用快照无法解析", errETLAccess)
		}
	}
	return s.checkRunAccess(actor.user, store.Definition{ID: run.DefinitionID, Doc: run.Snapshot}, refs)
}

func (h *handlers) connectionGrants(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	id := r.PathValue("id")
	if _, err := h.s.st.GetConnection(id); err != nil {
		failErr(w, err)
		return
	}
	grants, err := h.s.st.ConnectionGrants(id)
	if err != nil {
		failErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"grants": grants})
}

func (h *handlers) saveConnectionGrants(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	var body struct {
		Grants map[string]string `json:"grants"`
	}
	if err := decode(r, &body); err != nil || body.Grants == nil {
		failErr(w, errors.New("请提供连接授权表"))
		return
	}
	for user, mode := range body.Grants {
		if user == "" || (mode != "read" && mode != "write") {
			failErr(w, errors.New("连接授权须指定用户与只读或读写权限"))
			return
		}
		if h.s.userRole != nil {
			role, err := h.s.userRole(user)
			if err != nil {
				failErr(w, err)
				return
			}
			if role == "" {
				failErr(w, errors.New("授权用户不存在"))
				return
			}
		}
	}
	id := r.PathValue("id")
	if err := h.s.st.SetConnectionGrants(id, body.Grants); err != nil {
		failErr(w, err)
		return
	}
	h.s.audit(userOf(r), "配置数据集成连接授权", id, "成功")
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *handlers) requireConnection(w http.ResponseWriter, r *http.Request) bool {
	if !h.requireEditor(w, r) {
		return false
	}
	if isAdmin(r) {
		return true
	}
	grants, err := h.s.st.GrantedConnections(userOf(r))
	if err != nil {
		failErr(w, err)
		return false
	}
	if grants[r.PathValue("id")] == "" {
		failErr(w, fmt.Errorf("%w：需要此连接的授权", errETLAccess))
		return false
	}
	return true
}

func (h *handlers) allowDocument(w http.ResponseWriter, r *http.Request, doc json.RawMessage) bool {
	if isAdmin(r) {
		return true
	}
	grants, err := h.s.st.GrantedConnections(userOf(r))
	if err == nil {
		err = h.s.checkConnectionUse(doc, grants)
	}
	if err != nil {
		failErr(w, err)
		return false
	}
	return true
}

// checkConnectionUse 以执行用的节点配置检查直接连接，未知连接型步骤按读写处理。
func (s *Service) checkConnectionUse(doc json.RawMessage, grants map[string]string) error {
	var definition struct {
		Nodes []struct {
			Type   string          `json:"type"`
			Config json.RawMessage `json:"config"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(doc, &definition); err != nil {
		return fmt.Errorf("%w：无法解析节点配置", errETLAccess)
	}
	for _, n := range definition.Nodes {
		if len(n.Config) == 0 {
			continue
		}
		var cfg struct {
			Connection string `json:"connection"`
			SQL        string `json:"sql"`
		}
		if err := json.Unmarshal(n.Config, &cfg); err != nil {
			return fmt.Errorf("%w：无法校验节点配置", errETLAccess)
		}
		if cfg.Connection == "" {
			continue
		}
		read := n.Type == "table_input" || n.Type == "db_lookup" || n.Type == "sql_value"
		mode := grants[cfg.Connection]
		if mode != "write" && !(mode == "read" && read) {
			return fmt.Errorf("%w：节点 %s 所需的连接授权未授予", errETLAccess, n.Type)
		}
		if strings.Contains(cfg.SQL, "#{") {
			cfgRow, err := s.st.GetConnection(cfg.Connection)
			if err != nil {
				return err
			}
			d, ok := conn.Get(cfgRow.DBType)
			if !ok {
				return fmt.Errorf("不支持的连接类型")
			}
			refs, err := sqltext.Scan(cfg.SQL, d.Lexer())
			if err != nil {
				return fmt.Errorf("%w：无法校验 SQL 参数", errETLAccess)
			}
			for _, ref := range refs {
				if ref.Raw {
					return fmt.Errorf("%w：此操作仅接受绑定参数，请使用固定表名或模式名", errETLAccess)
				}
			}
		}
	}
	return nil
}

func (s *Service) checkRunAccess(user string, def store.Definition, refs map[string]runRef) error {
	modes, err := s.st.GrantedModes(user)
	if err != nil {
		return err
	}
	grants, err := s.st.GrantedConnections(user)
	if err != nil {
		return err
	}
	if modes[def.ID] == "" {
		return fmt.Errorf("%w：此定义没有运行授权", errETLAccess)
	}
	if err := s.checkConnectionUse(def.Doc, grants); err != nil {
		return err
	}
	for id, ref := range refs {
		if modes[id] == "" {
			return fmt.Errorf("%w：作业引用的定义未授权", errETLAccess)
		}
		if err := s.checkConnectionUse(ref.Doc, grants); err != nil {
			return err
		}
	}
	return nil
}
