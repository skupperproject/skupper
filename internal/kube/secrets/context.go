package secrets

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/skupperproject/skupper/internal/qdr"
	corev1 "k8s.io/api/core/v1"
)

const (
	AnnotationKeyTlsPriorValidRevisions = "skupper.io/tls-prior-valid-revisions"

	annotationKeySslProfileContext = "internal.skupper.io/tls-profile-context"
)

// IsTlsCredentialSecret reports whether a secret should be treated as TLS credentials.
// Presence checks stay permissive; kube-adaptor determines usable contents per sslProfile.
func IsTlsCredentialSecret(secret *corev1.Secret) bool {
	if secret == nil || secret.Data == nil || secret.Type == corev1.SecretTypeBasicAuth {
		return false
	}
	if secret.Type == corev1.SecretTypeTLS {
		return true
	}
	if secret.Type == corev1.SecretTypeOpaque || secret.Type == "" {
		return len(secret.Data["ca.crt"]) > 0
	}
	return false
}

type profileContext struct {
	ProfileName        string `json:"profileName"`
	Ordinal            uint64 `json:"ordinal"`
	OldestValidOrdinal uint64 `json:"oldestValidOrdinal,omitempty"`
	ContentSHA256      string `json:"contentSHA256,omitempty"`
}

type profileContextSet []profileContext

// resolveProfileContext associates Secret content with a durable revision.
// Persisted and config revisions set its lower bound on every call.
// New content and legacy contexts without checksums advance the revision.
func resolveProfileContext(secret *corev1.Secret, contexts profileContextSet, profileName string, ordinal, oldest, prior uint64) (profileContext, error) {
	var persisted profileContext
	found, invalid := false, false
	for _, entry := range contexts {
		if entry.ProfileName != profileName {
			continue
		}
		invalid = invalid || found || entry.OldestValidOrdinal > entry.Ordinal
		ordinal = max(ordinal, entry.Ordinal, entry.OldestValidOrdinal)
		oldest = max(oldest, entry.OldestValidOrdinal)
		persisted, found = entry, true
	}
	var sum [32]byte
	updateSecretChecksum(secret, &sum)
	contentSum := fmt.Sprintf("%x", sum)
	next := max(ordinal, oldest)
	if invalid || persisted.ContentSHA256 != contentSum || next > persisted.Ordinal {
		if next == ^uint64(0) {
			return profileContext{}, fmt.Errorf("TLS revision exhausted for profile %s", profileName)
		}
		next++
	}
	if prior <= next {
		oldest = max(oldest, next-prior)
	}
	return profileContext{
		ProfileName: profileName, Ordinal: next, OldestValidOrdinal: oldest, ContentSHA256: contentSum,
	}, nil
}

// PlanTLSProfiles resolves revisions using the Secret and maximum observed config revisions.
// Persist the returned Secret before publishing the profiles in router configs.
func PlanTLSProfiles(secret *corev1.Secret, profiles map[string]qdr.SslProfile, prior uint64) (*corev1.Secret, map[string]qdr.SslProfile, error) {
	previous, _, err := fromSecret(secret)
	if err != nil {
		// Rebuild unreadable context from observed config revisions and current content.
		previous = nil
	}
	if override, ok := secret.Annotations[AnnotationKeyTlsPriorValidRevisions]; ok {
		if parsed, err := strconv.ParseUint(override, 10, 64); err == nil {
			prior = parsed
		}
	}
	contexts := slices.Clone(previous)
	resolved := make(map[string]qdr.SslProfile, len(profiles))
	for name, profile := range profiles {
		association, err := resolveProfileContext(secret, previous, name, profile.Ordinal, profile.OldestValidOrdinal, prior)
		if err != nil {
			return nil, nil, err
		}
		contexts = slices.DeleteFunc(contexts, func(c profileContext) bool { return c.ProfileName == name })
		contexts = append(contexts, association)
		profile.Ordinal = association.Ordinal
		profile.OldestValidOrdinal = association.OldestValidOrdinal
		resolved[name] = profile
	}
	copy := secret.DeepCopy()
	if _, err := updateSecret(copy, contexts); err != nil {
		return nil, nil, err
	}
	return copy, resolved, nil
}

func orderByProfileName(p1, p2 profileContext) int {
	return strings.Compare(p1.ProfileName, p2.ProfileName)
}

func equivalent(this, that profileContextSet) bool {
	if len(this) != len(that) {
		return false
	}
	if len(this) == 0 {
		return true
	}
	pThis := this
	pThat := that
	if !slices.IsSortedFunc(pThis, orderByProfileName) {
		pThis = slices.Clone(pThis)
		slices.SortFunc(pThis, orderByProfileName)
	}
	if !slices.IsSortedFunc(pThat, orderByProfileName) {
		pThat = slices.Clone(pThat)
		slices.SortFunc(pThat, orderByProfileName)
	}
	for i := range pThis {
		if pThis[i] != pThat[i] {
			return false
		}
	}
	return true
}

func fromSecret(secret *corev1.Secret) (profileContextSet, bool, error) {
	var context profileContextSet
	if secret == nil || secret.Annotations == nil {
		return context, false, nil
	}
	val, ok := secret.Annotations[annotationKeySslProfileContext]
	if !ok {
		return context, false, nil
	}
	return context, true, json.Unmarshal([]byte(val), &context)
}

func updateSecret(secret *corev1.Secret, context profileContextSet) (bool, error) {
	if len(context) == 0 {
		if secret.Annotations != nil {
			_, ok := secret.Annotations[annotationKeySslProfileContext]
			if ok {
				delete(secret.Annotations, annotationKeySslProfileContext)
				return true, nil
			}
		}
		return false, nil
	}
	slices.SortFunc(context, orderByProfileName)
	prev, _, err := fromSecret(secret)
	if err == nil && equivalent(prev, context) {
		return false, nil
	}
	raw, err := json.Marshal(context)
	if err != nil {
		return true, err
	}
	if secret.Annotations == nil {
		secret.Annotations = make(map[string]string)
	}
	secret.Annotations[annotationKeySslProfileContext] = string(raw)
	return true, nil
}

// updateSecretChecksum updates a sha256 checksum with a Secret's Data fields.
// Returns true when updated.
func updateSecretChecksum(secret *corev1.Secret, checksum *[32]byte) bool {
	var tmp [32]byte
	hash := sha256.New()
	keys := make([]string, 0, len(secret.Data))
	for key := range secret.Data {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		fmt.Fprintf(hash, ":%s:%d:", key, len(secret.Data[key]))
		hash.Write(secret.Data[key])
	}
	hash.Sum(tmp[:0])
	if bytes.Equal(checksum[:], tmp[:]) {
		return false
	}
	copy(checksum[:], tmp[:])
	return true
}
