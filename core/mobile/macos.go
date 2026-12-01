package mxpyrdcore

import "mxpyrd/internal/session"

// PeerIsMobile reports whether the connected host is a phone (it announced
// session.FeatureMobile), so the macOS viewer shows Back / Home / Recents.
func (s *Session) PeerIsMobile() bool {
	c := s.c()
	if c == nil {
		return false
	}
	f, ok := c.HostFeatures()
	return ok && f&session.FeatureMobile != 0
}
