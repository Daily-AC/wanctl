package relay

import (
	"errors"
	"net/http"
	"strings"

	"wanctl/internal/notify"
)

func (r *Relay) registerUser(mux *http.ServeMux) {
	mux.HandleFunc("/u/friends", r.userFriends)
	mux.HandleFunc("/u/friends/request", r.userFriendHandler("request"))
	mux.HandleFunc("/u/friends/accept", r.userFriendHandler("accept"))
	mux.HandleFunc("/u/friends/decline", r.userFriendHandler("decline"))
	mux.HandleFunc("/u/friends/remove", r.userFriendHandler("remove"))
	mux.HandleFunc("/u/users/lookup", r.userLookup)
	mux.HandleFunc("/u/shares", r.userShares)
	mux.HandleFunc("/u/shares/grant", r.userShareGrant)
	mux.HandleFunc("/u/shares/manage", r.userShareManage)
	mux.HandleFunc("/u/shares/revoke", r.userShareRevoke)
	mux.HandleFunc("/u/scoped-tokens", r.userScopedTokens)
	mux.HandleFunc("/u/scoped-tokens/revoke", r.userScopedTokenRevoke)
	mux.HandleFunc("/u/notify", r.userNotify)
	mux.HandleFunc("/u/notify/test", r.userNotifyTest)
	mux.HandleFunc("/u/devices/notify", r.userDeviceNotify)
	mux.HandleFunc("/u/telemetry-pref", r.userTelemetryPref)
}

func (r *Relay) requireUserStore(w http.ResponseWriter, req *http.Request) (string, bool) {
	namespace, ok := r.auth(w, req)
	if !ok {
		writeErrorToken(w, http.StatusUnauthorized, "unauthorized")
		return "", false
	}
	if r.portalNS != "" && namespace == r.portalNS {
		writeErrorToken(w, http.StatusForbidden, "forbidden")
		return "", false
	}
	if r.admin == nil {
		http.Error(w, "Postgres admin store is not configured", http.StatusServiceUnavailable)
		return "", false
	}
	return namespace, true
}

func friendError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrNoSuchUser):
		writeErrorToken(w, http.StatusNotFound, ErrNoSuchUser.Error())
	case errors.Is(err, ErrNoSuchFriend):
		writeErrorToken(w, http.StatusNotFound, ErrNoSuchFriend.Error())
	case errors.Is(err, ErrNamespaceConflict):
		writeErrorToken(w, http.StatusConflict, "invalid-friend")
	default:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func (r *Relay) userFriends(w http.ResponseWriter, req *http.Request) {
	namespace, ok := r.requireUserStore(w, req)
	if !ok || !requireMethod(w, req, http.MethodGet) {
		return
	}
	r.listFriends(w, namespace)
}

func (r *Relay) listFriends(w http.ResponseWriter, namespace string) {
	friends, err := r.admin.ListFriends(namespace)
	writeJSONOrError(w, map[string]any{"friends": friends}, err)
}

func (r *Relay) userFriendHandler(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		namespace, ok := r.requireUserStore(w, req)
		if !ok || !requireMethod(w, req, http.MethodPost) {
			return
		}
		if peer, ok := decodeNamespace(w, req); ok {
			r.applyFriendAction(w, namespace, peer, action)
		}
	}
}

func (r *Relay) applyFriendAction(w http.ResponseWriter, namespace, peer, action string) {
	var status string
	var err error
	switch action {
	case "request":
		status, err = r.admin.FriendRequest(namespace, peer, r.portalNS)
	case "accept":
		err = r.admin.FriendAccept(namespace, peer)
	case "decline":
		err = r.admin.FriendDecline(namespace, peer)
	case "remove":
		err = r.admin.FriendRemove(namespace, peer)
	}
	if err != nil {
		friendError(w, err)
		return
	}
	if action == "remove" {
		r.closeRevokedShares(namespace, peer)
		r.notifySatellitesInvalidate(namespace, "", "share_revoked")
		r.notifySatellitesInvalidate(peer, "", "share_revoked")
	}
	if action == "request" {
		if status == "pending" {
			r.emitAccountEvent(peer, notify.Event{
				Event: "friend.requested", Peer: namespace,
				Message: namespace + " sent you a friend request",
			})
		}
		writeJSON(w, map[string]string{"status": status})
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (r *Relay) userLookup(w http.ResponseWriter, req *http.Request) {
	if _, ok := r.requireUserStore(w, req); !ok || !requireMethod(w, req, http.MethodGet) {
		return
	}
	r.lookupUser(w, req)
}

func (r *Relay) lookupUser(w http.ResponseWriter, req *http.Request) {
	namespace, ok := requireQueryParam(w, req, "namespace")
	if !ok {
		return
	}
	exists, err := r.admin.LookupUser(namespace)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !exists {
		writeErrorToken(w, http.StatusNotFound, ErrNoSuchUser.Error())
		return
	}
	writeJSON(w, map[string]string{"namespace": namespace})
}

func (r *Relay) userShares(w http.ResponseWriter, req *http.Request) {
	namespace, ok := r.requireUserStore(w, req)
	if !ok || !requireMethod(w, req, http.MethodGet) {
		return
	}
	givenRows, err := r.admin.ListACL(namespace)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	given := make([]map[string]any, 0, len(givenRows))
	for _, row := range givenRows {
		given = append(given, map[string]any{
			"id": row["id"], "device": row["device"],
			"grantee": row["grantee"], "perms": SharedGrant, "manage": row["manage"] == true,
		})
	}
	received, err := r.admin.ListReceivedACL(namespace)
	writeJSONOrError(w, map[string]any{"given": given, "received": received}, err)
}

type userShareBody struct {
	Device  string `json:"device"`
	Grantee string `json:"grantee"`
	Manage  bool   `json:"manage"`
}

func decodeUserShareBody(w http.ResponseWriter, req *http.Request) (userShareBody, bool) {
	var body userShareBody
	if !decodeJSON(w, req, &body) {
		return body, false
	}
	body.Device = strings.TrimSpace(body.Device)
	body.Grantee = strings.TrimSpace(body.Grantee)
	if body.Device == "" || body.Grantee == "" {
		http.Error(w, "device and grantee required", http.StatusBadRequest)
		return body, false
	}
	return body, true
}

func (r *Relay) userShareGrant(w http.ResponseWriter, req *http.Request) {
	namespace, ok := r.requireUserStore(w, req)
	if !ok || !requireMethod(w, req, http.MethodPost) {
		return
	}
	body, ok := decodeUserShareBody(w, req)
	if !ok {
		return
	}
	device, ok := r.resolveOwnedDevice(w, namespace, body.Device)
	if !ok {
		return
	}
	id, err := r.admin.GrantACL(namespace, device, body.Grantee, body.Manage)
	if errors.Is(err, ErrNotFriends) {
		writeErrorToken(w, http.StatusForbidden, ErrNotFriends.Error())
		return
	}
	if err == nil {
		r.notifySatellitesInvalidate(namespace, "", "acl_changed")
	}
	writeJSONOrError(w, map[string]int{"id": id}, err)
}

func (r *Relay) userShareManage(w http.ResponseWriter, req *http.Request) {
	namespace, ok := r.requireUserStore(w, req)
	if !ok || !requireMethod(w, req, http.MethodPost) {
		return
	}
	body, ok := decodeUserShareBody(w, req)
	if !ok {
		return
	}
	r.setShareManage(w, namespace, body.Device, body.Grantee, body.Manage)
}

func (r *Relay) userShareRevoke(w http.ResponseWriter, req *http.Request) {
	namespace, ok := r.requireUserStore(w, req)
	if !ok || !requireMethod(w, req, http.MethodPost) {
		return
	}
	var body struct {
		ID      int    `json:"id"`
		Device  string `json:"device"`
		Grantee string `json:"grantee"`
	}
	if !decodeJSON(w, req, &body) {
		return
	}
	body.Device = strings.TrimSpace(body.Device)
	body.Grantee = strings.TrimSpace(body.Grantee)
	if body.ID <= 0 && (body.Device == "" || body.Grantee == "") {
		http.Error(w, "id or device and grantee required", http.StatusBadRequest)
		return
	}
	device, ok := r.resolveOwnedDevice(w, namespace, body.Device)
	if !ok {
		return
	}
	revoked, err := r.admin.RevokeACLMatch(namespace, body.ID, device, body.Grantee)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !revoked {
		writeErrorToken(w, http.StatusNotFound, "not-found")
		return
	}
	r.closeRevokedShares(namespace)
	r.notifySatellitesInvalidate(namespace, "", "share_revoked")
	w.WriteHeader(http.StatusOK)
}

func (r *Relay) adminFriends(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdminStore(w, req) || !requireMethod(w, req, http.MethodGet) {
		return
	}
	namespace, ok := requireQueryParam(w, req, "namespace")
	if !ok {
		return
	}
	r.listFriends(w, namespace)
}

func (r *Relay) adminFriendHandler(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if !r.requireAdminStore(w, req) || !requireMethod(w, req, http.MethodPost) {
			return
		}
		var body struct {
			Namespace string `json:"namespace"`
			Peer      string `json:"peer"`
		}
		if !decodeJSON(w, req, &body) {
			return
		}
		body.Namespace = strings.TrimSpace(body.Namespace)
		body.Peer = strings.TrimSpace(body.Peer)
		if body.Namespace == "" || body.Peer == "" {
			http.Error(w, "namespace and peer required", http.StatusBadRequest)
			return
		}
		r.applyFriendAction(w, body.Namespace, body.Peer, action)
	}
}

func (r *Relay) adminUserLookup(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdminStore(w, req) || !requireMethod(w, req, http.MethodGet) {
		return
	}
	r.lookupUser(w, req)
}
