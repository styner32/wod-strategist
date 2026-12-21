import {
  buildVideoFeedbackTimeline,
  filterVideoFeedbackItems,
  findActiveFeedbackIds,
  formatFeedbackTime,
  type VideoFeedbackChunkInput,
  type VideoFeedbackHighlightInput,
} from "./videoFeedbackTimeline";

describe("videoFeedbackTimeline", () => {
  it("uses verified media offsets only and never falls back to capture-clock start_secs", () => {
    const chunks: VideoFeedbackChunkInput[] = [
      {
        id: 1,
        status: "COMPLETED",
        output: "허리를 세우세요",
        exercise_type: "Power Clean",
        start_secs: 5,
        end_secs: 15,
        media_start_secs: null,
        media_end_secs: null,
        heart_rate_bpm: 152,
      },
      {
        id: 2,
        status: "COMPLETED",
        output: "팔꿈치를 빠르게 올리세요",
        exercise_type: "Power Clean",
        start_secs: 100,
        end_secs: 110,
        media_start_secs: 20,
        media_end_secs: 30,
        heart_rate_bpm: 0,
      },
      {
        id: 3,
        status: "PENDING",
        output: "아직 분석 중",
        media_start_secs: 0,
        media_end_secs: 10,
      },
    ];

    const items = buildVideoFeedbackTimeline(chunks, [], "ko");
    expect(items).toHaveLength(2);

    expect(items[0]).toMatchObject({
      id: "rt-2",
      source: "realtime",
      startSecs: 20,
      endSecs: 30,
      isMapped: true,
      movement: "Power Clean",
      coachingText: "팔꿈치를 빠르게 올리세요",
      hasContent: true,
    });
    expect(items[0].heartRateBpm).toBeUndefined();

    expect(items[1]).toMatchObject({
      id: "rt-1",
      source: "realtime",
      startSecs: null,
      endSecs: null,
      isMapped: false,
      movement: "Power Clean",
      coachingText: "허리를 세우세요",
      heartRateBpm: 152,
      hasContent: true,
    });
  });

  it("prefers valid contextual coaching, preserves distinct base coaching, and strips code blocks or JSON", () => {
    const chunks: VideoFeedbackChunkInput[] = [
      {
        id: 10,
        status: "COMPLETED",
        output: '```observed_signals\n{"reps":3}\n```\n기본 코칭 문구',
        media_start_secs: 10,
        media_end_secs: 20,
        contextual_coaching: {
          current_chunk_id: 10,
          source_chunk_ids: [9],
          sources: [],
          text: { ko: "직전 세트 대비 엉덩이 유지", en: "Keep hips down vs prior set" },
        },
        capture_assessment: {
          state: "needs_adjustment",
          issue: "framing",
          advice: { ko: "발끝까지 보이게 조정", en: "Include feet in frame" },
        },
      },
      {
        id: 11,
        status: "COMPLETED",
        output: '{"coaching_feedback":"JSON 코칭 문구"}',
        media_start_secs: 20,
        media_end_secs: 30,
        contextual_coaching: {
          current_chunk_id: 999,
          source_chunk_ids: [],
          sources: [],
          text: { ko: "잘못된 청크 ID", en: "Wrong chunk id" },
        },
        capture_assessment: {
          state: "good",
          advice: { ko: "양호", en: "Good" },
        },
      },
      {
        id: 12,
        status: "COMPLETED",
        output: "[NO_EXERCISE]",
        exercise_type: "[NO_EXERCISE]",
        media_start_secs: 30,
        media_end_secs: 40,
      },
    ];

    const koItems = buildVideoFeedbackTimeline(chunks, [], "ko");
    expect(koItems[0]).toMatchObject({
      id: "rt-10",
      coachingText: "직전 세트 대비 엉덩이 유지",
      baseCoachingText: "기본 코칭 문구",
      isContextual: true,
      captureAdvice: "발끝까지 보이게 조정",
      captureIssue: "framing",
      hasContent: true,
    });
    expect(koItems[1]).toMatchObject({
      id: "rt-11",
      coachingText: "JSON 코칭 문구",
      isContextual: false,
      hasContent: true,
    });
    expect(koItems[1].baseCoachingText).toBeUndefined();
    expect(koItems[1].captureAdvice).toBeUndefined();
    expect(koItems[2]).toMatchObject({
      id: "rt-12",
      hasContent: false,
    });
    expect(koItems[2].movement).toBeUndefined();
    expect(koItems[2].coachingText).toBeUndefined();

    const enItems = buildVideoFeedbackTimeline(chunks, [], "en");
    expect(enItems[0].coachingText).toBe("Keep hips down vs prior set");
    expect(enItems[0].captureAdvice).toBe("Include feet in frame");
  });

  it("maps v2 observations and v1 legacy highlights to outcomes while skipping neutral events and evaluation metadata", () => {
    const highlights: VideoFeedbackHighlightInput[] = [
      {
        version: 2,
        startSeconds: 10,
        endSeconds: 30,
        type: "mixed_form",
        movement: "DB Front Rack Walking Lunge",
        observations: [
          {
            startSeconds: 10,
            endSeconds: 18,
            type: "positive_form",
            reason: "일정한 깊이로 수행함",
          },
          {
            startSeconds: 18,
            endSeconds: 22,
            type: "technique_event",
            reason: "방향 전환 구간",
          },
          {
            startSeconds: 22,
            endSeconds: 26,
            type: "form_issue",
            reason: "앞무릎이 안쪽으로 흔들림",
          },
          {
            startSeconds: 26,
            endSeconds: 30,
            type: "fatigue_onset",
            reason: "상체 기울어짐 증가",
          },
        ],
      },
      {
        version: 2,
        startSeconds: 30,
        endSeconds: 40,
        type: "best_form",
        movement: "Row",
        observations: [],
      },
      {
        startSeconds: 40,
        endSeconds: 50,
        type: "worst_form",
        movement: "Air Squat",
        reason: "하단에서 뒤꿈치가 들림",
      },
      {
        startSeconds: 50,
        endSeconds: 60,
        type: "key_moment",
        movement: "Burpee",
        reason: "전환 순간",
      },
      {
        startSeconds: 60,
        endSeconds: 70,
        type: "mixed_form",
        movement: "Thruster",
        reason: "복합 구간",
      },
    ];

    const withConfidence = highlights.map((h) => ({
      ...h,
      observations: h.observations?.map((o) => ({ ...o, confidence: 0.93, verified: true })),
    })) as VideoFeedbackHighlightInput[];

    const items = buildVideoFeedbackTimeline([], withConfidence, "ko");
    expect(items).toEqual([
      {
        id: "obs-0-0",
        source: "observed",
        startSecs: 10,
        endSecs: 18,
        isMapped: true,
        movement: "DB Front Rack Walking Lunge",
        hasContent: true,
        outcome: "good",
        observationText: "일정한 깊이로 수행함",
      },
      {
        id: "obs-0-2",
        source: "observed",
        startSecs: 22,
        endSecs: 26,
        isMapped: true,
        movement: "DB Front Rack Walking Lunge",
        hasContent: true,
        outcome: "needs_work",
        observationText: "앞무릎이 안쪽으로 흔들림",
      },
      {
        id: "obs-0-3",
        source: "observed",
        startSecs: 26,
        endSecs: 30,
        isMapped: true,
        movement: "DB Front Rack Walking Lunge",
        hasContent: true,
        outcome: "fatigue",
        observationText: "상체 기울어짐 증가",
      },
      {
        id: "obs-2",
        source: "observed",
        startSecs: 40,
        endSecs: 50,
        isMapped: true,
        movement: "Air Squat",
        hasContent: true,
        outcome: "needs_work",
        observationText: "하단에서 뒤꿈치가 들림",
      },
    ]);
    expect("confidence" in items[0]).toBe(false);
    expect("verified" in items[0]).toBe(false);
  });

  it("sorts realtime before observed on equal start times, filters empty chunks, and matches simultaneous active IDs", () => {
    const items = buildVideoFeedbackTimeline(
      [
        {
          id: 1,
          status: "COMPLETED",
          output: "코칭 1",
          media_start_secs: 10,
          media_end_secs: 20,
        },
        {
          id: 2,
          status: "COMPLETED",
          output: "[NO_EXERCISE]",
          media_start_secs: 20,
          media_end_secs: 30,
        },
      ],
      [
        {
          version: 2,
          startSeconds: 10,
          endSeconds: 15,
          type: "best_form",
          movement: "Clean",
          observations: [{ startSeconds: 10, endSeconds: 15, type: "positive_form", reason: "좋음" }],
        },
      ],
      "ko",
    );

    expect(items.map((item) => item.id)).toEqual(["rt-1", "obs-0-0", "rt-2"]);

    expect(filterVideoFeedbackItems(items, "all", false).map((i) => i.id)).toEqual([
      "rt-1",
      "obs-0-0",
    ]);
    expect(filterVideoFeedbackItems(items, "all", true).map((i) => i.id)).toEqual([
      "rt-1",
      "obs-0-0",
      "rt-2",
    ]);
    expect(filterVideoFeedbackItems(items, "realtime", false).map((i) => i.id)).toEqual(["rt-1"]);
    expect(filterVideoFeedbackItems(items, "observed", false).map((i) => i.id)).toEqual(["obs-0-0"]);

    expect([...findActiveFeedbackIds(items, 12)]).toEqual(["rt-1", "obs-0-0"]);
    expect([...findActiveFeedbackIds(items, 16)]).toEqual(["rt-1"]);
    expect([...findActiveFeedbackIds(items, 20)]).toEqual(["rt-2"]);
    expect([...findActiveFeedbackIds(items, -1)]).toEqual([]);
  });

  it("formats feedback timestamps safely", () => {
    expect(formatFeedbackTime(null)).toBe("—");
    expect(formatFeedbackTime(-1)).toBe("—");
    expect(formatFeedbackTime(0)).toBe("0:00");
    expect(formatFeedbackTime(65.9)).toBe("1:05");
  });
});
