package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	baselineFeatureVersion = 1
	temporalFeatureVersion = 2
	temporalPoseChannels   = 87
	temporalAccChannels    = 5

	lockRetryMax  = 400 * time.Millisecond
	lockRetryStep = 25 * time.Millisecond
)

var (
	// ErrLocked indicates train/data/<profile>/.decisions.lock is currently held by another writer.
	ErrLocked = errors.New("검수 파일이 다른 작업(import 등)에 의해 잠시 잠겨 있습니다. 잠시 후 다시 시도하세요.")
	// ErrValidation indicates malformed or out-of-range user input.
	ErrValidation = errors.New("입력 값이 올바르지 않습니다.")
	// ErrForbiddenPath indicates a media path escaped the allowed directory or extension list.
	ErrForbiddenPath = errors.New("허용되지 않은 미디어 경로입니다.")
)

// ConflictError indicates POST /api/import would overwrite existing decisions or relabels.
type ConflictError struct {
	Conflicts int
	Message   string
}

func (e *ConflictError) Error() string {
	return e.Message
}

var allowedMediaExts = map[string]bool{
	".mp4":  true,
	".mov":  true,
	".webm": true,
	".jpg":  true,
	".png":  true,
}

var validDecisions = map[string]bool{
	"pending": true,
	"accept":  true,
	"reject":  true,
}

// Store provides locked, atomic access to one profile directory under train/data/<profile>.
type Store struct {
	Profile     int
	DataDir     string
	RepoRoot    string
	writeJSONFn func(string, any) error
}

func (s *Store) writeJSON(filePath string, payload any) error {
	if s.writeJSONFn != nil {
		return s.writeJSONFn(filePath, payload)
	}
	return writeJSONAtomic(filePath, payload)
}

// NewStore creates a Store for the given profile directory.
func NewStore(profile int, dataDir, repoRoot string) *Store {
	return &Store{
		Profile:  profile,
		DataDir:  dataDir,
		RepoRoot: repoRoot,
	}
}

func (s *Store) withDecisionsLock(fn func() error) error {
	if err := os.MkdirAll(filepath.Join(s.DataDir, "sessions"), 0o700); err != nil {
		return err
	}
	lockPath := filepath.Join(s.DataDir, ".decisions.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()

	deadline := time.Now().Add(lockRetryMax)
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			return err
		}
		if time.Now().After(deadline) {
			return ErrLocked
		}
		time.Sleep(lockRetryStep)
	}
	defer func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	}()
	return fn()
}

func readJSONFile(filePath string, out any) (bool, error) {
	b, err := os.ReadFile(filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if err := json.Unmarshal(b, out); err != nil {
		return false, fmt.Errorf("JSON 파싱 실패 (%s): %w", filepath.Base(filePath), err)
	}
	return true, nil
}

func writeBytesAtomic(filePath string, data []byte) error {
	dir := filepath.Dir(filePath)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, filePath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func writeJSONAtomic(filePath string, payload any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(payload); err != nil {
		return err
	}
	data := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	return writeBytesAtomic(filePath, data)
}

func orderedCatalog(cat map[string]CatalogItem) []CatalogItem {
	items := make([]CatalogItem, 0, len(cat))
	for _, item := range cat {
		items = append(items, item)
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Sort != items[j].Sort {
			return items[i].Sort > items[j].Sort
		}
		if items[i].RecordID != items[j].RecordID {
			return items[i].RecordID > items[j].RecordID
		}
		return items[i].SessionID > items[j].SessionID
	})
	return items
}

func isTrainableMovement(movement string) bool {
	folded := strings.ToLower(strings.TrimSpace(movement))
	return folded != "" && folded != "rest" && folded != "휴식"
}

func isRestMovement(movement string) bool {
	folded := strings.ToLower(strings.TrimSpace(movement))
	return folded == "rest" || folded == "휴식"
}

// labelFingerprint matches train/learn.py label_fingerprint byte-for-byte.
// SetEscapeHTML(false) is critical so "&" (e.g. "Clean & Jerk") is never escaped as \u0026.
func labelFingerprint(pairs [][2]string, featureVersion int) string {
	norm := make([][2]string, len(pairs))
	for i, p := range pairs {
		norm[i] = [2]string{p[0], strings.TrimSpace(p[1])}
	}
	sort.Slice(norm, func(i, j int) bool {
		if norm[i][0] != norm[j][0] {
			return norm[i][0] < norm[j][0]
		}
		return norm[i][1] < norm[j][1]
	})
	payload := struct {
		FeatureVersion int         `json:"feature_version"`
		Pairs          [][2]string `json:"pairs"`
	}{
		FeatureVersion: featureVersion,
		Pairs:          norm,
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(payload)
	raw := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func loadReviewedModelMeta(modelPath string) (*ReviewedModelMeta, error) {
	var raw map[string]json.RawMessage
	ok, err := readJSONFile(modelPath, &raw)
	if err != nil || !ok || len(raw) == 0 {
		return nil, err
	}
	var meta ReviewedModelMeta
	if err := json.Unmarshal(mustMarshal(raw), &meta); err != nil {
		return nil, err
	}
	if _, hasFV := raw["feature_version"]; hasFV {
		meta.HasFeatureVersion = true
	}
	if _, hasFP := raw["label_fingerprint"]; hasFP {
		meta.HasFingerprint = true
	}
	if _, hasMSI := raw["model_sample_ids"]; hasMSI {
		meta.HasModelSampleIDs = true
	}
	if tsRaw, exists := raw["trained_sessions"]; exists {
		var tsMap map[string]map[string]json.RawMessage
		if err := json.Unmarshal(tsRaw, &tsMap); err == nil && tsMap != nil {
			meta.HasTrainedSess = true
			if meta.TrainedSessions == nil {
				meta.TrainedSessions = map[string]TrainedSessionMeta{}
			}
			for sid, recRaw := range tsMap {
				rec := meta.TrainedSessions[sid]
				if _, hasFP := recRaw["label_fingerprint"]; hasFP {
					rec.HasFingerprint = true
				}
				meta.TrainedSessions[sid] = rec
			}
		}
	}
	return &meta, nil
}

func mustMarshal(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func expectedModelSampleIDs(rows []RowView) map[string][]string {
	var videoIDs, sensorIDs []string
	videoMovs := map[string]bool{}
	sensorMovs := map[string]bool{}
	for _, r := range rows {
		if r.Decision != "accept" || !isTrainableMovement(r.Movement) {
			continue
		}
		mov := strings.TrimSpace(r.Movement)
		videoIDs = append(videoIDs, r.ID)
		videoMovs[mov] = true
		if r.HasSensor {
			sensorIDs = append(sensorIDs, r.ID)
			sensorMovs[mov] = true
		}
	}
	out := map[string][]string{}
	if len(videoMovs) >= 2 {
		slices.Sort(videoIDs)
		out["video"] = videoIDs
	}
	if len(sensorMovs) >= 2 {
		slices.Sort(sensorIDs)
		out["sensor"] = sensorIDs
	}
	return out
}

func expectedSessionModels(rows []RowView, modelIDs map[string][]string) []string {
	accepted := map[string]bool{}
	for _, r := range rows {
		if r.Decision == "accept" && isTrainableMovement(r.Movement) {
			accepted[r.ID] = true
		}
	}
	var out []string
	for kind, mids := range modelIDs {
		for _, id := range mids {
			if accepted[id] {
				out = append(out, kind)
				break
			}
		}
	}
	slices.Sort(out)
	return out
}

func modelSampleIDsEqual(saved, current map[string][]string) bool {
	if len(saved) != len(current) {
		return false
	}
	for k, curIDs := range current {
		savIDs, ok := saved[k]
		if !ok {
			return false
		}
		sCopy := slices.Clone(savIDs)
		cCopy := slices.Clone(curIDs)
		slices.Sort(sCopy)
		slices.Sort(cCopy)
		if !slices.Equal(sCopy, cCopy) {
			return false
		}
	}
	return true
}

// sessionTrainStatus ports train/learn.py session_train_status.
func sessionTrainStatus(item CatalogItem, rows []RowView, artifact *ReviewedModelMeta, expectedModels []string) (string, string) {
	if item.Status == "skipped" {
		return "skipped", "반복없음"
	}
	if item.Status != "ready" {
		return "unsynced", "미수집"
	}
	pending := 0
	var acceptedIDs []string
	var acceptedPairs [][2]string
	for _, r := range rows {
		if r.Decision == "pending" {
			pending++
		}
		if r.Decision == "accept" && isTrainableMovement(r.Movement) {
			acceptedIDs = append(acceptedIDs, r.ID)
			acceptedPairs = append(acceptedPairs, [2]string{r.ID, r.Movement})
		}
	}
	slices.Sort(acceptedIDs)
	if len(acceptedIDs) == 0 {
		if pending > 0 {
			return "needs_review", fmt.Sprintf("검수대기(대기 %d)", pending)
		}
		return "no_accepted", "채택없음"
	}
	if artifact == nil {
		return "untrained", "미학습(재학습필요)"
	}
	if !artifact.HasTrainedSess {
		return "needs_retrain", "재학습필요(이력미기록)"
	}
	if !artifact.HasFeatureVersion || !artifact.HasFingerprint {
		return "needs_retrain", "재학습필요(이력미확인)"
	}
	if artifact.FeatureVersion == nil || *artifact.FeatureVersion != baselineFeatureVersion {
		return "stale", "판정변경(재학습필요)"
	}
	rec, exists := artifact.TrainedSessions[item.SessionID]
	trainedIDs := slices.Clone(rec.SampleIDs)
	slices.Sort(trainedIDs)
	if exists && slices.Equal(trainedIDs, acceptedIDs) {
		if !rec.HasFingerprint || rec.LabelFingerprint == "" {
			return "needs_retrain", "재학습필요(이력미확인)"
		}
		curFP := labelFingerprint(acceptedPairs, baselineFeatureVersion)
		if rec.LabelFingerprint != curFP {
			return "stale", "판정변경(재학습필요)"
		}
		if expectedModels != nil {
			recModels := slices.Clone(rec.Models)
			expModels := slices.Clone(expectedModels)
			slices.Sort(recModels)
			slices.Sort(expModels)
			if !slices.Equal(recModels, expModels) {
				return "stale", "입력변경(재학습필요)"
			}
		}
		if pending > 0 {
			return "partial_trained", fmt.Sprintf("일부학습(대기 %d)", pending)
		}
		return "trained", "학습완료"
	}
	if len(trainedIDs) == 0 {
		return "untrained", "미학습(재학습필요)"
	}
	return "stale", "판정변경(재학습필요)"
}

func baselineStatusLabel(rows []RowView, artifact *ReviewedModelMeta) string {
	if artifact == nil {
		return "미학습"
	}
	if artifact.TrainedSampleIDs == nil || !artifact.HasFeatureVersion || !artifact.HasFingerprint || !artifact.HasModelSampleIDs {
		return "재학습필요"
	}
	if artifact.FeatureVersion == nil || *artifact.FeatureVersion != baselineFeatureVersion {
		return "재학습필요"
	}
	trainedIDs := slices.Clone(artifact.TrainedSampleIDs)
	slices.Sort(trainedIDs)
	var acceptedIDs []string
	var acceptedPairs [][2]string
	for _, r := range rows {
		if r.Decision == "accept" && isTrainableMovement(r.Movement) {
			acceptedIDs = append(acceptedIDs, r.ID)
			acceptedPairs = append(acceptedPairs, [2]string{r.ID, r.Movement})
		}
	}
	slices.Sort(acceptedIDs)
	if !slices.Equal(trainedIDs, acceptedIDs) {
		return "재학습필요"
	}
	if artifact.LabelFingerprint != labelFingerprint(acceptedPairs, baselineFeatureVersion) {
		return "재학습필요"
	}
	if !modelSampleIDsEqual(artifact.ModelSampleIDs, expectedModelSampleIDs(rows)) {
		return "재학습필요"
	}
	return "최신"
}

func isCompatibleTemporalMeta(meta *TemporalModelMeta) bool {
	if meta == nil || meta.FeatureVersion == nil || *meta.FeatureVersion != temporalFeatureVersion {
		return false
	}
	if meta.Config.PreprocessVersion == nil || *meta.Config.PreprocessVersion != temporalFeatureVersion {
		return false
	}
	if meta.Config.PoseChannels == nil || *meta.Config.PoseChannels != temporalPoseChannels {
		return false
	}
	if meta.Config.AccChannels == nil || *meta.Config.AccChannels != temporalAccChannels {
		return false
	}
	return true
}

func clipLocalAnchors(anchors []TrackingAnchor, clipStart, clipEnd float64) []TrackingAnchor {
	local := make([]TrackingAnchor, 0)
	for _, a := range anchors {
		if a.T >= clipStart-2.0 && a.T <= clipEnd+2.0 {
			local = append(local, TrackingAnchor{
				T:          round3(a.T - clipStart),
				Box2D:      a.Box2D,
				Confidence: a.Confidence,
			})
		}
	}
	if len(local) > 0 {
		return local
	}
	mid := 0.5 * (clipStart + clipEnd)
	var nearest *TrackingAnchor
	bestDt := 0.0
	for i := range anchors {
		dt := math.Abs(anchors[i].T - mid)
		if dt <= 10.0 && (nearest == nil || dt < bestDt) {
			bestDt = dt
			nearest = &anchors[i]
		}
	}
	if nearest == nil {
		return []TrackingAnchor{}
	}
	return []TrackingAnchor{{
		T:          round3(nearest.T - clipStart),
		Box2D:      nearest.Box2D,
		Confidence: nearest.Confidence,
		Nearest:    true,
	}}
}

func round3(v float64) float64 {
	return math.Round(v*1000) / 1000
}

func (s *Store) cmdPrefix() string {
	py := "python3"
	if s.RepoRoot != "" {
		if info, err := os.Stat(filepath.Join(s.RepoRoot, "train", ".venv", "bin", "python")); err == nil && !info.IsDir() {
			py = "train/.venv/bin/python"
		}
	}
	if s.Profile != 1 {
		return fmt.Sprintf("%s train/run.py --profile %d", py, s.Profile)
	}
	return fmt.Sprintf("%s train/run.py", py)
}

func (s *Store) loadCatalog() (map[string]CatalogItem, error) {
	cat := map[string]CatalogItem{}
	_, err := readJSONFile(filepath.Join(s.DataDir, "catalog.json"), &cat)
	return cat, err
}

func (s *Store) loadDecisionsAndRelabels() (map[string]string, map[string]string, error) {
	decisions := map[string]string{}
	if _, err := readJSONFile(filepath.Join(s.DataDir, "decisions.json"), &decisions); err != nil {
		return nil, nil, err
	}
	relabels := map[string]string{}
	if _, err := readJSONFile(filepath.Join(s.DataDir, "relabels.json"), &relabels); err != nil {
		return nil, nil, err
	}
	return decisions, relabels, nil
}

func (s *Store) loadSessionRawRows(cat map[string]CatalogItem) (map[string][]RawRow, map[string]string, error) {
	bySID := make(map[string][]RawRow)
	origByID := make(map[string]string)
	for _, item := range orderedCatalog(cat) {
		if item.Status != "ready" {
			continue
		}
		var rows []RawRow
		ok, err := readJSONFile(filepath.Join(s.DataDir, "sessions", item.SessionID, "rows.json"), &rows)
		if err != nil {
			return nil, nil, err
		}
		if !ok || len(rows) == 0 {
			return nil, nil, fmt.Errorf("저장한 샘플 목록이 없습니다: %s", item.SessionID)
		}
		bySID[item.SessionID] = rows
		for _, r := range rows {
			origByID[r.ID] = r.Movement
		}
	}
	return bySID, origByID, nil
}

func canonicalMovement(s string) string {
	cleaned := strings.TrimSpace(s)
	if isRestMovement(cleaned) {
		return "Rest"
	}
	return cleaned
}

func normalizeRow(r RawRow, decisions, relabels map[string]string) RowView {
	dec := decisions[r.ID]
	if !validDecisions[dec] {
		dec = "pending"
	}
	origMov := r.Movement
	effMov := origMov
	relabeled := false
	if custom, ok := relabels[r.ID]; ok {
		cleaned := canonicalMovement(custom)
		if cleaned != "" && cleaned != canonicalMovement(origMov) {
			effMov = cleaned
			relabeled = true
		}
	}
	sampleKind := r.SampleKind
	if relabeled {
		if isRestMovement(effMov) {
			sampleKind = "rest"
		} else {
			sampleKind = "rep"
		}
	} else if sampleKind == "" {
		if isRestMovement(effMov) {
			sampleKind = "rest"
		} else {
			sampleKind = "rep"
		}
	}
	clipStart := r.StartSec
	if r.ClipStartSec != nil {
		clipStart = *r.ClipStartSec
	}
	clipEnd := r.EndSec
	if r.ClipEndSec != nil {
		clipEnd = *r.ClipEndSec
	}
	coreStart := 0.0
	if r.CoreOffsetStart != nil {
		coreStart = *r.CoreOffsetStart
	}
	coreEnd := r.Seconds
	if r.CoreOffsetEnd != nil {
		coreEnd = *r.CoreOffsetEnd
	}
	confStatus := r.ConfirmationStatus
	if confStatus == "" {
		confStatus = "unconfirmed"
	}
	return RowView{
		ID:                 r.ID,
		Movement:           effMov,
		OriginalMovement:   origMov,
		Relabeled:          relabeled,
		Clip:               r.Clip,
		Decision:           dec,
		BlackFrames10fps:   r.BlackFrames10fps,
		StartSec:           r.StartSec,
		EndSec:             r.EndSec,
		SampleKind:         sampleKind,
		ClipStartSec:       clipStart,
		ClipEndSec:         clipEnd,
		CoreOffsetStart:    coreStart,
		CoreOffsetEnd:      coreEnd,
		ConfirmationStatus: confStatus,
		TrackingBoxes:      r.TrackingBoxes,
		RestSource:         r.RestSource,
		HasSensor:          r.AccX != nil,
		Anchors:            []TrackingAnchor{},
	}
}

func computeStatusesAndCounts(cat map[string]CatalogItem, rawBySID map[string][]RawRow, decisions, relabels map[string]string, baseline *ReviewedModelMeta) ([]SessionStatus, CountsSummary, string) {
	items := orderedCatalog(cat)
	statuses := make([]SessionStatus, 0, len(items))
	viewsBySID := make(map[string][]RowView, len(items))
	var allRows []RowView
	var counts CountsSummary
	for _, item := range items {
		raws := rawBySID[item.SessionID]
		views := make([]RowView, len(raws))
		for i, r := range raws {
			rv := normalizeRow(r, decisions, relabels)
			views[i] = rv
			allRows = append(allRows, rv)
			counts.Total++
			switch rv.Decision {
			case "accept":
				counts.Accept++
			case "reject":
				counts.Reject++
			default:
				counts.Pending++
			}
		}
		viewsBySID[item.SessionID] = views
	}
	expModelIDs := expectedModelSampleIDs(allRows)
	anyStale := false
	for _, item := range items {
		views := viewsBySID[item.SessionID]
		expModels := expectedSessionModels(views, expModelIDs)
		code, label := sessionTrainStatus(item, views, baseline, expModels)
		if code == "stale" || code == "needs_retrain" {
			anyStale = true
		}
		statuses = append(statuses, SessionStatus{
			SessionID:        item.SessionID,
			TrainStatusCode:  code,
			TrainStatusLabel: label,
		})
	}
	baseStatus := baselineStatusLabel(allRows, baseline)
	if anyStale && baseStatus == "최신" {
		baseStatus = "재학습필요"
	}
	return statuses, counts, baseStatus
}

type pyFloat float64

func (f pyFloat) MarshalJSON() ([]byte, error) {
	v := float64(f)
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return nil, fmt.Errorf("non-finite float in fingerprint: %v", v)
	}
	if v == 0 {
		if math.Signbit(v) {
			return []byte("-0.0"), nil
		}
		return []byte("0.0"), nil
	}
	abs := math.Abs(v)
	var s string
	if abs >= 1e-4 && abs < 1e16 {
		s = strconv.FormatFloat(v, 'f', -1, 64)
		if !strings.ContainsRune(s, '.') {
			s += ".0"
		}
	} else {
		s = strconv.FormatFloat(v, 'e', -1, 64)
	}
	return []byte(s), nil
}

type fileSigTuple struct {
	Exists  bool
	MtimeNs int64
	Size    int64
}

func statFileSig(p string) fileSigTuple {
	if p == "" {
		return fileSigTuple{}
	}
	st, err := os.Stat(p)
	if err != nil || st.IsDir() {
		return fileSigTuple{}
	}
	return fileSigTuple{Exists: true, MtimeNs: st.ModTime().UnixNano(), Size: st.Size()}
}

type predictionRowSig struct {
	ID       string
	PoseFile string
	PoseSig  fileSigTuple
	AccFile  string
	AccSig   fileSigTuple
}

func (r predictionRowSig) MarshalJSON() ([]byte, error) {
	arr := [9]any{
		r.ID, r.PoseFile, r.PoseSig.Exists, r.PoseSig.MtimeNs, r.PoseSig.Size,
		r.AccFile, r.AccSig.Exists, r.AccSig.MtimeNs, r.AccSig.Size,
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(arr); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func compareBool(a, b bool) int {
	if a == b {
		return 0
	}
	if !a {
		return -1
	}
	return 1
}

func compareFileSig(a, b fileSigTuple) int {
	if c := compareBool(a.Exists, b.Exists); c != 0 {
		return c
	}
	if a.MtimeNs != b.MtimeNs {
		if a.MtimeNs < b.MtimeNs {
			return -1
		}
		return 1
	}
	if a.Size != b.Size {
		if a.Size < b.Size {
			return -1
		}
		return 1
	}
	return 0
}

func resolveTemporalArtifact(modelsDir, mode string, meta *TemporalModelMeta) (string, string) {
	if meta == nil {
		return "", ""
	}
	if meta.Artifacts != nil && meta.Artifacts.ONNX != nil {
		name := strings.TrimSpace(*meta.Artifacts.ONNX)
		if name != "" {
			cand := filepath.Join(modelsDir, name)
			if st, err := os.Stat(cand); err == nil && !st.IsDir() {
				return "onnx", cand
			}
		}
	} else {
		cand := filepath.Join(modelsDir, "temporal_"+mode+".onnx")
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return "onnx", cand
		}
	}
	ptName := "temporal_" + mode + ".pt"
	if meta.Artifacts != nil && strings.TrimSpace(meta.Artifacts.PT) != "" {
		ptName = strings.TrimSpace(meta.Artifacts.PT)
	}
	cand := filepath.Join(modelsDir, ptName)
	if st, err := os.Stat(cand); err == nil && !st.IsDir() {
		return "torch", cand
	}
	return "", ""
}

func selectPredictionModel(modelsDir string) (string, *TemporalModelMeta) {
	cands := map[string]*TemporalModelMeta{}
	for _, mode := range []string{"reviewed", "preview"} {
		var meta TemporalModelMeta
		ok, err := readJSONFile(filepath.Join(modelsDir, "temporal_"+mode+".json"), &meta)
		if err != nil || !ok || !isCompatibleTemporalMeta(&meta) || len(meta.Classes) < 2 {
			continue
		}
		if _, artPath := resolveTemporalArtifact(modelsDir, mode, &meta); artPath != "" {
			mCopy := meta
			cands[mode] = &mCopy
		}
	}
	if len(cands) == 0 {
		return "", nil
	}
	rev, hasRev := cands["reviewed"]
	prev, hasPrev := cands["preview"]
	if hasRev && hasPrev {
		if len(prev.Classes) > len(rev.Classes) {
			return "preview", prev
		}
		return "reviewed", rev
	}
	if hasRev {
		return "reviewed", rev
	}
	return "preview", prev
}

// predictionCacheFingerprint matches train/run.py _prediction_cache_fingerprint byte-for-byte.
func predictionCacheFingerprint(mode string, meta *TemporalModelMeta, dataDir, modelsDir string, rawRows []RawRow, poseByID map[string]PoseClipMeta) (string, bool) {
	_, artPath := resolveTemporalArtifact(modelsDir, mode, meta)
	if artPath == "" {
		return "", false
	}
	artStat, err := os.Stat(artPath)
	if err != nil || artStat.IsDir() {
		return "", false
	}
	artSig := [3]any{filepath.Base(artPath), artStat.ModTime().UnixNano(), artStat.Size()}

	pv := temporalFeatureVersion
	if meta.Config.PreprocessVersion != nil {
		pv = *meta.Config.PreprocessVersion
	}
	minCov := 0.2
	if meta.Config.MinCoverage != nil {
		minCov = *meta.Config.MinCoverage
	}
	classes := make([]string, len(meta.Classes))
	copy(classes, meta.Classes)
	trainedIDs := make([]string, len(meta.TrainedSampleIDs))
	copy(trainedIDs, meta.TrainedSampleIDs)
	slices.Sort(trainedIDs)

	onnxDiff := json.RawMessage("null")
	if trimmed := bytes.TrimSpace(meta.ONNXMaxDiff); len(trimmed) > 0 {
		onnxDiff = json.RawMessage(trimmed)
	}

	rowSigs := make([]predictionRowSig, 0, len(rawRows))
	for _, r := range rawRows {
		pm, ok := poseByID[r.ID]
		if !ok || pm.PoseFile == "" {
			continue
		}
		accFile := r.AccFile
		accFull := ""
		if accFile != "" {
			accFull = filepath.Join(dataDir, filepath.FromSlash(accFile))
		}
		rowSigs = append(rowSigs, predictionRowSig{
			ID:       r.ID,
			PoseFile: pm.PoseFile,
			PoseSig:  statFileSig(filepath.Join(dataDir, filepath.FromSlash(pm.PoseFile))),
			AccFile:  accFile,
			AccSig:   statFileSig(accFull),
		})
	}
	slices.SortFunc(rowSigs, func(a, b predictionRowSig) int {
		if a.ID != b.ID {
			return strings.Compare(a.ID, b.ID)
		}
		if a.PoseFile != b.PoseFile {
			return strings.Compare(a.PoseFile, b.PoseFile)
		}
		if c := compareFileSig(a.PoseSig, b.PoseSig); c != 0 {
			return c
		}
		if a.AccFile != b.AccFile {
			return strings.Compare(a.AccFile, b.AccFile)
		}
		return compareFileSig(a.AccSig, b.AccSig)
	})

	payload := struct {
		Artifact          [3]any             `json:"artifact"`
		Classes           []string           `json:"classes"`
		LabelFingerprint  string             `json:"label_fingerprint"`
		MinCoverage       pyFloat            `json:"min_coverage"`
		Mode              string             `json:"mode"`
		ONNXMaxDiff       json.RawMessage    `json:"onnx_max_diff"`
		PreprocessVersion int                `json:"preprocess_version"`
		Rows              []predictionRowSig `json:"rows"`
		TrainedSampleIDs  []string           `json:"trained_sample_ids"`
		Version           int                `json:"version"`
	}{
		Artifact:          artSig,
		Classes:           classes,
		LabelFingerprint:  meta.LabelFingerprint,
		MinCoverage:       pyFloat(minCov),
		Mode:              mode,
		ONNXMaxDiff:       onnxDiff,
		PreprocessVersion: pv,
		Rows:              rowSigs,
		TrainedSampleIDs:  trainedIDs,
		Version:           3,
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		return "", false
	}
	raw := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), true
}

func (s *Store) loadPredictionCache(rawRows []RawRow, poseByID map[string]PoseClipMeta) (PredMeta, map[string]CachedPrediction) {
	emptyMeta := PredMeta{Mode: "", Classes: []string{}}
	modelsDir := filepath.Join(s.DataDir, "models")
	var cache PredictionCacheDoc
	ok, err := readJSONFile(filepath.Join(modelsDir, "temporal_predictions.json"), &cache)
	if err != nil || !ok || cache.Version != 3 || cache.Fingerprint == "" {
		return emptyMeta, nil
	}
	selMode, selMeta := selectPredictionModel(modelsDir)
	if selMeta == nil || selMode != cache.ModelMode {
		return emptyMeta, nil
	}
	if !slices.Equal(cache.ModelClasses, selMeta.Classes) {
		return emptyMeta, nil
	}
	expectedFP, ok := predictionCacheFingerprint(selMode, selMeta, s.DataDir, modelsDir, rawRows, poseByID)
	if !ok || cache.Fingerprint != expectedFP {
		return emptyMeta, nil
	}
	classes := cache.ModelClasses
	if classes == nil {
		classes = []string{}
	}
	return PredMeta{
		Mode:    cache.ModelMode,
		Backend: cache.Backend,
		Classes: classes,
	}, cache.Predictions
}

func (s *Store) loadModelSummary(allRows []RowView, baseline *ReviewedModelMeta, anyStale bool) ModelSummary {
	modelsDir := filepath.Join(s.DataDir, "models")
	var summary ModelSummary

	summary.Baseline.Status = baselineStatusLabel(allRows, baseline)
	if anyStale && summary.Baseline.Status == "최신" {
		summary.Baseline.Status = "재학습필요"
	}
	if baseline != nil {
		summary.Baseline.Present = true
		summary.Baseline.Samples = len(baseline.TrainedSampleIDs)
		summary.Baseline.Sessions = len(baseline.TrainedSessions)
	}

	var tMeta TemporalModelMeta
	if ok, err := readJSONFile(filepath.Join(modelsDir, "temporal_reviewed.json"), &tMeta); err == nil && ok {
		summary.Temporal.Present = true
		summary.Temporal.Compatible = isCompatibleTemporalMeta(&tMeta)
		summary.Temporal.Classes = len(tMeta.Classes)
		summary.Temporal.Samples = len(tMeta.TrainedSampleIDs)
		cv := tMeta.Evaluation.CrossDayGroupKFold
		if cv.Evaluated && cv.ExerciseScored != nil && *cv.ExerciseScored > 0 {
			acc := cv.Accuracy
			f1 := cv.MacroF1
			summary.Temporal.Evaluated = true
			summary.Temporal.Accuracy = &acc
			summary.Temporal.MacroF1 = &f1
		} else if cv.Evaluated {
			summary.Temporal.EvalNeedsRefresh = true
		}
	}

	for _, mode := range []string{"reviewed", "preview"} {
		var cMeta CounterModelMeta
		if ok, err := readJSONFile(filepath.Join(modelsDir, "counter_"+mode+".json"), &cMeta); err == nil && ok {
			summary.Counter.Present = true
			summary.Counter.Mode = mode
			summary.Counter.Classes = len(cMeta.Classes)
			summary.Counter.Bouts = len(cMeta.TrainedBoutIDs)
			cv := cMeta.Evaluation.CrossDayGroupKFold
			if cv.Evaluated {
				mae := cv.RepMAE
				f1 := cv.TimingF1
				summary.Counter.Evaluated = true
				summary.Counter.RepMAE = &mae
				summary.Counter.TimingF1 = &f1
			}
			break
		}
	}
	return summary
}

// LoadBootstrap loads the full Studio state under the cooperative decisions file lock.
func (s *Store) LoadBootstrap() (BootstrapResponse, error) {
	var resp BootstrapResponse
	err := s.withDecisionsLock(func() error {
		cat, err := s.loadCatalog()
		if err != nil {
			return err
		}
		decisions, relabels, err := s.loadDecisionsAndRelabels()
		if err != nil {
			return err
		}
		rawBySID, _, err := s.loadSessionRawRows(cat)
		if err != nil {
			return err
		}
		baseline, err := loadReviewedModelMeta(filepath.Join(s.DataDir, "models", "reviewed.json"))
		if err != nil {
			return err
		}
		items := orderedCatalog(cat)
		poseBySID := make(map[string]map[string]PoseClipMeta, len(items))
		allPoseClips := make(map[string]PoseClipMeta)
		var allRawRows []RawRow
		for _, item := range items {
			allRawRows = append(allRawRows, rawBySID[item.SessionID]...)
			if item.Status == "ready" {
				sessDir := filepath.Join(s.DataDir, "sessions", item.SessionID)
				var pDoc PoseIndexDoc
				if ok, _ := readJSONFile(filepath.Join(sessDir, "pose_index.json"), &pDoc); ok && pDoc.Clips != nil {
					poseBySID[item.SessionID] = pDoc.Clips
					for rid, pm := range pDoc.Clips {
						allPoseClips[rid] = pm
					}
				}
			}
		}
		predMeta, preds := s.loadPredictionCache(allRawRows, allPoseClips)

		sessions := make([]SessionView, 0, len(items))
		var allRows []RowView
		movementSet := map[string]bool{"Rest": true}
		var counts CountsSummary
		anyStale := false

		for _, item := range items {
			raws := rawBySID[item.SessionID]
			sessDir := filepath.Join(s.DataDir, "sessions", item.SessionID)
			var anchors []TrackingAnchor
			if item.Status == "ready" {
				var tDoc TrackingDoc
				if ok, _ := readJSONFile(filepath.Join(sessDir, "tracking.json"), &tDoc); ok {
					anchors = tDoc.Anchors
				}
			}
			poseClips := poseBySID[item.SessionID]
			views := make([]RowView, 0, len(raws))
			for _, r := range raws {
				rv := normalizeRow(r, decisions, relabels)
				if m := strings.TrimSpace(rv.Movement); m != "" {
					movementSet[m] = true
				}
				if m := strings.TrimSpace(rv.OriginalMovement); m != "" {
					movementSet[m] = true
				}
				rv.Anchors = clipLocalAnchors(anchors, rv.ClipStartSec, rv.ClipEndSec)
				if pm, ok := poseClips[rv.ID]; ok {
					rv.QAPreview = pm.QAPreview
				}
				if preds != nil {
					if p, ok := preds[rv.ID]; ok {
						conf := p.Conf
						t2conf := p.Top2Conf
						rv.PredMovement = p.Pred
						rv.PredConf = &conf
						rv.PredTop2 = p.Top2
						rv.PredTop2Conf = &t2conf
						rv.PredTrained = p.Trained
					}
				}
				views = append(views, rv)
				allRows = append(allRows, rv)
				counts.Total++
				switch rv.Decision {
				case "accept":
					counts.Accept++
				case "reject":
					counts.Reject++
				default:
					counts.Pending++
				}
			}
			sessions = append(sessions, SessionView{
				CatalogItem: item,
				Rows:        views,
			})
		}

		expModelIDs := expectedModelSampleIDs(allRows)
		for i := range sessions {
			expModels := expectedSessionModels(sessions[i].Rows, expModelIDs)
			code, label := sessionTrainStatus(sessions[i].CatalogItem, sessions[i].Rows, baseline, expModels)
			if code == "stale" || code == "needs_retrain" {
				anyStale = true
			}
			sessions[i].TrainStatusCode = code
			sessions[i].TrainStatusLabel = label
		}

		movements := make([]string, 0, len(movementSet))
		for m := range movementSet {
			movements = append(movements, m)
		}
		sort.Strings(movements)

		resp = BootstrapResponse{
			Profile:   s.Profile,
			Sessions:  sessions,
			Movements: movements,
			PredMeta:  predMeta,
			Models:    s.loadModelSummary(allRows, baseline, anyStale),
			Counts:    counts,
			CmdPrefix: s.cmdPrefix(),
		}
		return nil
	})
	return resp, err
}

// PatchDecisions atomically updates one or more sample decisions in decisions.json.
func (s *Store) PatchDecisions(updates map[string]string) (PatchDecisionsResponse, error) {
	var resp PatchDecisionsResponse
	if len(updates) == 0 {
		return resp, fmt.Errorf("%w: 변경할 판정이 비어 있습니다.", ErrValidation)
	}
	err := s.withDecisionsLock(func() error {
		cat, err := s.loadCatalog()
		if err != nil {
			return err
		}
		rawBySID, origByID, err := s.loadSessionRawRows(cat)
		if err != nil {
			return err
		}
		decisions, relabels, err := s.loadDecisionsAndRelabels()
		if err != nil {
			return err
		}
		for id, val := range updates {
			if _, ok := origByID[id]; !ok {
				return fmt.Errorf("%w: 알 수 없는 샘플 ID (%s)", ErrValidation, id)
			}
			if !validDecisions[val] {
				return fmt.Errorf("%w: 허용되지 않은 판정 값 (%s)", ErrValidation, val)
			}
		}
		baseline, err := loadReviewedModelMeta(filepath.Join(s.DataDir, "models", "reviewed.json"))
		if err != nil {
			return err
		}
		for id, val := range updates {
			decisions[id] = val
		}
		if err := s.writeJSON(filepath.Join(s.DataDir, "decisions.json"), decisions); err != nil {
			return err
		}
		statuses, counts, baseStatus := computeStatusesAndCounts(cat, rawBySID, decisions, relabels, baseline)
		resp = PatchDecisionsResponse{
			Saved:           len(updates),
			Counts:          counts,
			SessionStatuses: statuses,
			BaselineStatus:  baseStatus,
		}
		return nil
	})
	return resp, err
}

// PatchRelabels atomically updates or resets sample relabels in relabels.json.
func (s *Store) PatchRelabels(updates map[string]string) (PatchRelabelsResponse, error) {
	var resp PatchRelabelsResponse
	if len(updates) == 0 {
		return resp, fmt.Errorf("%w: 변경할 종목 교정이 비어 있습니다.", ErrValidation)
	}
	err := s.withDecisionsLock(func() error {
		cat, err := s.loadCatalog()
		if err != nil {
			return err
		}
		rawBySID, origByID, err := s.loadSessionRawRows(cat)
		if err != nil {
			return err
		}
		decisions, relabels, err := s.loadDecisionsAndRelabels()
		if err != nil {
			return err
		}
		for id := range updates {
			if _, ok := origByID[id]; !ok {
				return fmt.Errorf("%w: 알 수 없는 샘플 ID (%s)", ErrValidation, id)
			}
		}
		baseline, err := loadReviewedModelMeta(filepath.Join(s.DataDir, "models", "reviewed.json"))
		if err != nil {
			return err
		}
		for id, val := range updates {
			cleaned := canonicalMovement(val)
			if cleaned == "" || cleaned == canonicalMovement(origByID[id]) {
				delete(relabels, id)
			} else {
				relabels[id] = cleaned
			}
		}
		if err := s.writeJSON(filepath.Join(s.DataDir, "relabels.json"), relabels); err != nil {
			return err
		}
		statuses, _, baseStatus := computeStatusesAndCounts(cat, rawBySID, decisions, relabels, baseline)
		resp = PatchRelabelsResponse{
			Saved:           len(updates),
			Relabels:        relabels,
			SessionStatuses: statuses,
			BaselineStatus:  baseStatus,
		}
		return nil
	})
	return resp, err
}

// ImportDecisions imports a v2 motion-decisions.json payload into decisions.json and relabels.json.
func (s *Store) ImportDecisions(req ImportDecisionsRequest) (ImportDecisionsResponse, error) {
	var resp ImportDecisionsResponse
	if req.Version != 2 || len(req.Decisions) == 0 {
		return resp, fmt.Errorf("%w: 현재 검수 화면에서 내보낸 v2 motion-decisions.json이 필요합니다.", ErrValidation)
	}
	err := s.withDecisionsLock(func() error {
		cat, err := s.loadCatalog()
		if err != nil {
			return err
		}
		rawBySID, origByID, err := s.loadSessionRawRows(cat)
		if err != nil {
			return err
		}
		decisions, relabels, err := s.loadDecisionsAndRelabels()
		if err != nil {
			return err
		}
		for id, val := range req.Decisions {
			if _, ok := origByID[id]; !ok {
				return fmt.Errorf("%w: 샘플 ID가 현재 자료와 다릅니다 (%s)", ErrValidation, id)
			}
			if !validDecisions[val] {
				return fmt.Errorf("%w: 허용되지 않은 판정 값 (%s)", ErrValidation, val)
			}
		}
		conflicts := 0
		if !req.Replace {
			for id, val := range req.Decisions {
				cur := decisions[id]
				if cur != "" && cur != "pending" && cur != val {
					conflicts++
				}
			}
		}
		normalizedRelabels := make(map[string]string, len(req.Relabels))
		for id, val := range req.Relabels {
			if _, ok := origByID[id]; !ok {
				return fmt.Errorf("%w: 종목 교정 항목의 샘플 ID가 현재 자료와 다릅니다 (%s)", ErrValidation, id)
			}
			cleaned := canonicalMovement(val)
			target := ""
			if cleaned != "" && cleaned != canonicalMovement(origByID[id]) {
				target = cleaned
			}
			if !req.Replace {
				cur := canonicalMovement(relabels[id])
				if cur != "" && cur != target {
					conflicts++
				}
			}
			normalizedRelabels[id] = target
		}
		if req.Relabels != nil && req.RelabelsComplete {
			for id := range req.Decisions {
				if _, listed := normalizedRelabels[id]; listed {
					continue
				}
				if !req.Replace && canonicalMovement(relabels[id]) != "" {
					conflicts++
				}
				normalizedRelabels[id] = ""
			}
		}
		if conflicts > 0 {
			return &ConflictError{
				Conflicts: conflicts,
				Message:   fmt.Sprintf("기존 판정 또는 교정 %d건과 충돌합니다. 덮어쓰기를 확인하세요.", conflicts),
			}
		}
		baseline, err := loadReviewedModelMeta(filepath.Join(s.DataDir, "models", "reviewed.json"))
		if err != nil {
			return err
		}
		decPath := filepath.Join(s.DataDir, "decisions.json")
		origDecBytes, readErr := os.ReadFile(decPath)
		if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
			return readErr
		}
		origDecExisted := readErr == nil

		for id, val := range req.Decisions {
			decisions[id] = val
		}
		if err := s.writeJSON(decPath, decisions); err != nil {
			return err
		}
		relabelsChanged := 0
		if req.Relabels != nil {
			for id, target := range normalizedRelabels {
				cur := canonicalMovement(relabels[id])
				if target == "" {
					if cur != "" {
						relabelsChanged++
					}
					delete(relabels, id)
				} else {
					if cur != target {
						relabelsChanged++
					}
					relabels[id] = target
				}
			}
			relPath := filepath.Join(s.DataDir, "relabels.json")
			if relErr := s.writeJSON(relPath, relabels); relErr != nil {
				var rbErr error
				if origDecExisted {
					rbErr = writeBytesAtomic(decPath, origDecBytes)
				} else {
					if rmErr := os.Remove(decPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
						rbErr = rmErr
					}
				}
				if rbErr != nil {
					return fmt.Errorf("종목 교정 저장 실패 후 판정 파일 복구에도 실패했습니다(부분 반영됨): write=%w; rollback=%v", relErr, rbErr)
				}
				return relErr
			}
		}
		statuses, counts, baseStatus := computeStatusesAndCounts(cat, rawBySID, decisions, relabels, baseline)
		resp = ImportDecisionsResponse{
			Applied:         len(req.Decisions),
			RelabelsApplied: relabelsChanged,
			Counts:          counts,
			SessionStatuses: statuses,
			BaselineStatus:  baseStatus,
		}
		return nil
	})
	return resp, err
}

// ExportDecisions returns formatted v2 motion-decisions.json bytes for all current ready-session samples.
func (s *Store) ExportDecisions() ([]byte, error) {
	var out []byte
	err := s.withDecisionsLock(func() error {
		cat, err := s.loadCatalog()
		if err != nil {
			return err
		}
		_, origByID, err := s.loadSessionRawRows(cat)
		if err != nil {
			return err
		}
		decisions, relabels, err := s.loadDecisionsAndRelabels()
		if err != nil {
			return err
		}
		expDec := make(map[string]string, len(origByID))
		for id := range origByID {
			val := decisions[id]
			if !validDecisions[val] {
				val = "pending"
			}
			expDec[id] = val
		}
		expRel := map[string]string{}
		for id, mov := range relabels {
			if orig, ok := origByID[id]; ok {
				cleaned := canonicalMovement(mov)
				if cleaned != "" && cleaned != canonicalMovement(orig) {
					expRel[id] = cleaned
				}
			}
		}
		doc := ExportDecisionsDoc{
			Version:          2,
			Decisions:        expDec,
			Relabels:         expRel,
			RelabelsComplete: true,
		}
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		if err := enc.Encode(doc); err != nil {
			return err
		}
		out = buf.Bytes()
		return nil
	})
	return out, err
}

// ResolveMediaPath validates a requested media path and ensures it stays inside DataDir via allowed prefixes and extensions.
func (s *Store) ResolveMediaPath(rel string) (string, error) {
	if rel == "" || strings.ContainsRune(rel, 0) || strings.Contains(rel, `\`) {
		return "", ErrForbiddenPath
	}
	if strings.Contains(rel, "..") {
		return "", ErrForbiddenPath
	}
	cleaned := strings.TrimPrefix(path.Clean("/"+rel), "/")
	if cleaned == "" || cleaned == "." || strings.Contains(cleaned, "..") {
		return "", ErrForbiddenPath
	}
	if !strings.HasPrefix(cleaned, "sessions/") && !strings.HasPrefix(cleaned, "qa_previews/") {
		return "", ErrForbiddenPath
	}
	ext := strings.ToLower(path.Ext(cleaned))
	if !allowedMediaExts[ext] {
		return "", ErrForbiddenPath
	}
	rootReal, err := filepath.EvalSymlinks(s.DataDir)
	if err != nil {
		return "", err
	}
	candidate := filepath.Join(rootReal, filepath.FromSlash(cleaned))
	targetReal, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", os.ErrNotExist
		}
		return "", ErrForbiddenPath
	}
	prefix := rootReal + string(os.PathSeparator)
	if !strings.HasPrefix(targetReal, prefix) {
		return "", ErrForbiddenPath
	}
	info, err := os.Stat(targetReal)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", ErrForbiddenPath
	}
	return targetReal, nil
}
