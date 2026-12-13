package websocket

import (
	"errors"
	"net/http"
	"strings"

	"github.com/yedamao/wally/internal/tools"
)

const (
	// ApprovalsPath lists pending tool approval requests (GET /ui/approvals)
	// and serves per-request resolution (POST /ui/approvals/{id}).
	ApprovalsPath = "/ui/approvals"
	// maxApprovalBody caps POST /ui/approvals/{id} JSON payloads.
	maxApprovalBody = 4 << 10
)

// ApprovalListResponse is the body of GET /ui/approvals.
type ApprovalListResponse struct {
	Approvals []tools.ApprovalRequest `json:"approvals"`
}

// ApprovalResolveResponse is the body of POST /ui/approvals/{id}.
type ApprovalResolveResponse struct {
	Request  tools.ApprovalRequest  `json:"request"`
	Decision tools.ApprovalDecision `json:"decision"`
}

// serveApprovals answers GET /ui/approvals.
func (c *Channel) serveApprovals(w http.ResponseWriter, r *http.Request) {
	sessionKey := strings.TrimSpace(r.URL.Query().Get("session_key"))
	list := c.approvals.List(sessionKey)
	if list == nil {
		list = []tools.ApprovalRequest{}
	}
	writeJSON(w, ApprovalListResponse{Approvals: list})
}

type approvalResolveBody struct {
	Decision string `json:"decision"`
}

// resolveApproval answers POST /ui/approvals/{id} {"decision":"allow"|"allow_session"|"deny"}.
func (c *Channel) resolveApproval(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		http.Error(w, "approval id is required", http.StatusBadRequest)
		return
	}
	var body approvalResolveBody
	if err := decodeJSONBody(r, &body, maxApprovalBody); err != nil {
		http.Error(w, `body must be {"decision":"allow"|"allow_session"|"deny"}`, http.StatusBadRequest)
		return
	}
	dec := tools.ApprovalDecision(strings.ToLower(strings.TrimSpace(body.Decision)))
	req, err := c.approvals.Resolve(id, dec)
	if err != nil {
		if errors.Is(err, tools.ErrApprovalNotFound) {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	c.log.Info("websocket: approval resolved", "id", id, "tool", req.Tool, "decision", dec)
	writeJSON(w, ApprovalResolveResponse{Request: req, Decision: dec})
}
