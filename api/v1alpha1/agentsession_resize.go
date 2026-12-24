package v1alpha1

// NextPodSize is the compute preset a regular pod will use. Size M is the
// legacy default when the creation preset is absent.
func (s *AgentSession) NextPodSize() SizeClass {
	if change := s.Spec.SizeResize; change != nil {
		return change.Size
	}
	if s.Spec.Size == "" {
		return SizeM
	}
	return s.Spec.Size
}

func (s *AgentSession) HomeResizePending() bool {
	return s.Spec.HomeResize != nil && s.Spec.HomeResize.State == HomeResizePending
}

// HasResizeHomeRecord includes Refused requests, which release the UID binding
// but still prevent a later start from provisioning a fresh HOME.
func (s *AgentSession) HasResizeHomeRecord() bool {
	return s.Spec.HomeResize != nil || s.ResizeHomeUID() != ""
}

// ResizeHomeUID tracks the existing claim across later starts of a resized
// session. Absence preserves the legacy creation path.
func (s *AgentSession) ResizeHomeUID() string {
	if size := s.Spec.SizeResize; size != nil {
		return size.HomeUID
	}
	if resize := s.Spec.ResourceResize; resize != nil {
		return resize.HomeUID
	}
	if home := s.Spec.HomeResize; home != nil && home.State != HomeResizeRefused {
		return home.ClaimUID
	}
	return ""
}
