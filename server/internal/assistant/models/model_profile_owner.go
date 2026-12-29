package models

import (
	"strings"

	"github.com/nwverse/persona/server/internal/assistant/settings"
)

// ownerOnlyModelPurpose is the single model-side projection of the settings authorization policy. Profile tooling
// must evaluate the normalized image it will actually write, not the spelling of the request that produced it.
func ownerOnlyModelPurpose(id string) bool {
	return settings.OwnerOnlyModelConfigKey(ModelKey(id))
}

func modelProfileHasOwnerOnlyPurpose(p ModelProfile) bool {
	for id := range p.Purposes {
		if ownerOnlyModelPurpose(id) {
			return true
		}
	}
	return false
}

func modelProfileImageHasOwnerOnlyPurpose(image ModelProfileImage) bool {
	for id := range image.Purposes {
		if ownerOnlyModelPurpose(id) {
			return true
		}
	}
	return false
}

func modelProfileEditRequiresOwner(changed []string) bool {
	for _, field := range changed {
		if id, ok := strings.CutPrefix(field, "purposes."); ok && ownerOnlyModelPurpose(id) {
			return true
		}
	}
	return false
}

// modelProfileSwitchRequiresOwner examines the live source, complete target or composed rollback image, final writes,
// and every rollback object this operation consumes or evicts. Preview and apply call it under the same model lock.
func modelProfileSwitchRequiresOwner(ps ModelProfiles, active string, target *ModelProfile, rollback *ModelProfileImage, changed []string, deleted []ModelProfileImage) bool {
	for _, p := range ps.Profiles {
		if p.ID == active && modelProfileHasOwnerOnlyPurpose(p) {
			return true
		}
	}
	if target != nil && modelProfileHasOwnerOnlyPurpose(*target) {
		return true
	}
	if rollback != nil && modelProfileImageHasOwnerOnlyPurpose(*rollback) {
		return true
	}
	for _, id := range changed {
		if ownerOnlyModelPurpose(id) {
			return true
		}
	}
	for _, image := range deleted {
		if modelProfileImageHasOwnerOnlyPurpose(image) {
			return true
		}
	}
	return false
}

// modelProfileSwitchRollbackDeletions is exactly what pushRollback removes: every redo entry, then the oldest
// non-redo entries that exceed the bounded stack after appending the new before-image. A no-op switch passes nil.
func modelProfileSwitchRollbackDeletions(state ModelProfileState) []ModelProfileImage {
	stack := state.RollbackStack()
	deleted := make([]ModelProfileImage, 0)
	nonRedo := make([]ModelProfileImage, 0, len(stack))
	for _, image := range stack {
		if image.Redo {
			deleted = append(deleted, image)
		} else {
			nonRedo = append(nonRedo, image)
		}
	}
	if overflow := len(nonRedo) + 1 - MaxProfileRollbacks; overflow > 0 {
		deleted = append(deleted, nonRedo[:overflow]...)
	}
	return deleted
}

func modelProfileByID(ps ModelProfiles, id string) *ModelProfile {
	for _, p := range ps.Profiles {
		if p.ID == id {
			clone := CloneModelProfile(p)
			return &clone
		}
	}
	return nil
}

func modelProfileRemovalRequiresOwner(ps ModelProfiles, state ModelProfileState, tool string) bool {
	if tool == "model_profile_clear" {
		for _, p := range ps.Profiles {
			if modelProfileHasOwnerOnlyPurpose(p) {
				return true
			}
		}
		for _, image := range state.RollbackStack() {
			if modelProfileImageHasOwnerOnlyPurpose(image) {
				return true
			}
		}
		return false
	}
	for _, p := range ps.Profiles {
		if p.ID == state.Active && modelProfileHasOwnerOnlyPurpose(p) {
			return true
		}
	}
	return false
}
