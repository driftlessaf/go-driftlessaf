/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package githubreconciler

import (
	"net/url"
	"strconv"
	"strings"
)

// The fragment parameters of a key naming the GitHub App installation its
// events were delivered to (InstallationKey).
const (
	keyAppID          = "app"
	keyInstallationID = "installation"
)

// Installation names a GitHub App installation: the App and the
// installation's ID.
type Installation struct {
	AppID int64
	ID    int64
}

// valid reports whether inst names an installation.
func (inst Installation) valid() bool {
	return inst.AppID > 0 && inst.ID > 0
}

// InstallationKey returns key naming the App installation inst as a URL
// fragment, e.g. "https://github.com/o/r/pull/1#app=12&installation=34". It
// returns key unchanged when inst names no installation or key already has a
// fragment.
//
// The fragment makes it a different workqueue key from key, so only a queue
// whose reconciler is built WithInstallationKeys should be sent one.
// ParseURL ignores the fragment, so a reconciler without the option still
// reconciles the resource, with the fragment left in Resource.URL.
//
// A resource queued both ways is two keys. The workqueue serializes each
// key, not each resource, so the two can be reconciled at the same time,
// and a reconciler that requeues keeps both alive. Use the option only on a
// queue where that cannot happen in steady state: every producer names the
// installation (an App's webhook deliveries always carry it), and nothing
// queues the plain key, such as a resync, which never knows the
// installation. Plain keys still queued when producers switch over, and any
// delivery that lacks the headers below, are the exceptions; the
// reconciler's writes must tolerate a second concurrent reconcile of the
// same resource for those.
//
// Take inst.ID from the event payload's installation.id. Most payloads do
// not name the App, so inst.AppID comes from the delivery's
// X-GitHub-Hook-Installation-Target-ID header, and only when its
// X-GitHub-Hook-Installation-Target-Type is "integration": the header names
// whatever the webhook was created on, which for a repository or
// organization webhook is that repository or organization, not an App.
func InstallationKey(key string, inst Installation) string {
	if !inst.valid() || strings.Contains(key, "#") {
		return key
	}
	return key + "#" + url.Values{
		keyAppID:          {strconv.FormatInt(inst.AppID, 10)},
		keyInstallationID: {strconv.FormatInt(inst.ID, 10)},
	}.Encode()
}

// SplitInstallationKey splits an InstallationKey into the key it was made
// from and the installation it names. A key with no fragment, or one that
// names no installation, is returned whole with false.
func SplitInstallationKey(key string) (string, Installation, bool) {
	base, fragment, found := strings.Cut(key, "#")
	if !found {
		return key, Installation{}, false
	}
	values, err := url.ParseQuery(fragment)
	if err != nil {
		return key, Installation{}, false
	}
	app, err := strconv.ParseInt(values.Get(keyAppID), 10, 64)
	if err != nil {
		return key, Installation{}, false
	}
	id, err := strconv.ParseInt(values.Get(keyInstallationID), 10, 64)
	if err != nil {
		return key, Installation{}, false
	}
	inst := Installation{AppID: app, ID: id}
	if !inst.valid() {
		return key, Installation{}, false
	}
	return base, inst, true
}
