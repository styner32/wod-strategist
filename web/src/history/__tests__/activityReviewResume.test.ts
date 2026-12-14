import { describe, expect, it } from '@jest/globals';
import { activityReviewResumePath, type ActivitySummary } from '../../../../shared/activity';
import {
  activityReviewResumeReasonLabel,
  shouldShowActivityReviewResume,
} from '../activityReviewResume';

function makeSummary(overrides: Partial<ActivitySummary> = {}): ActivitySummary {
  return {
    version: 1,
    available: true,
    source_version: 'src-v1',
    review_version: 1,
    review_state: 'failed',
    coverage_scope: 'recorded_chunks',
    movements: [],
    unassessed: [],
    reviews: [],
    ...overrides,
  };
}

describe('activityReviewResume', () => {
  it('builds the resume endpoint URL with encoded sessionId and profile_id query', () => {
    expect(activityReviewResumePath('WOD-20261202-01JABC/1', 10)).toBe(
      '/sessions/WOD-20261202-01JABC%2F1/activity-review/resume?profile_id=10',
    );
  });

  it('shows the resume action only when summary is available and can_resume is true', () => {
    expect(shouldShowActivityReviewResume(undefined)).toBe(false);
    expect(shouldShowActivityReviewResume(null)).toBe(false);
    expect(shouldShowActivityReviewResume(makeSummary({ available: false, can_resume: true }))).toBe(false);
    expect(shouldShowActivityReviewResume(makeSummary({ can_resume: false }))).toBe(false);
    expect(shouldShowActivityReviewResume(makeSummary({ can_resume: true }))).toBe(true);
  });

  it('maps backend resume_reason codes to user-facing labels with a safe fallback', () => {
    expect(activityReviewResumeReasonLabel('enqueue_failed')).toContain('dispatch failed');
    expect(activityReviewResumeReasonLabel('execution_failed')).toContain('execution error');
    expect(activityReviewResumeReasonLabel('poll_enqueue_failed')).toContain('batch completion check');
    expect(activityReviewResumeReasonLabel('queue_timeout')).toContain('did not start');
    expect(activityReviewResumeReasonLabel('poll_stalled')).toContain('progress check');
    expect(activityReviewResumeReasonLabel('execution_stalled')).toContain('stopped reporting progress');
    expect(activityReviewResumeReasonLabel('incomplete_windows')).toContain('unfinished');
    expect(activityReviewResumeReasonLabel('unknown_reason')).toContain('paused before finishing');
  });
});
