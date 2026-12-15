import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import type { ActivitySummary } from '../../shared/activity';
import { ActivitySummaryPanel } from '../src/history/components/ActivitySummaryPanel';

it('reads the completed WOD separately from the earlier chunk review', () => {
  const props = { sessionId: 'WOD-20261215-TEST', profileId: 10, sourceUpdatedAt: '2026-12-15T01:00:00Z' };
  const key = ['activity-summary', props.profileId, props.sessionId];
  const summary: ActivitySummary = {
    version: 1, review_version: 1, available: true, review_state: 'partial',
    coverage_scope: 'recorded_chunks', source_version: 'v1', unassessed: [], reviews: [],
    movements: [{ movement: 'Clean & Jerk', unit: 'reps', count: 14, seconds: 0 }],
  };
  const client = new QueryClient({ defaultOptions: { queries: { gcTime: Infinity } } });
  client.setQueryData(key, summary);
  client.setQueryData<ActivitySummary>([...key, props.sourceUpdatedAt], {
    ...summary, totals_source: 'workout_progress',
    movements: [{ ...summary.movements[0], count: 28 }],
  });
  const markup = renderToStaticMarkup(
    createElement(QueryClientProvider, { client }, createElement(ActivitySummaryPanel, props)),
  );
  client.clear();

  expect(markup).toContain('28 observed repetitions');
  expect(markup).not.toContain('14 observed repetitions');
  expect(markup).toContain('Totals from full WOD analysis · Chunk review partial');
});

it('distinguishes out-of-frame intervals with and without sensor movement', () => {
  const sessionId = 'WOD-20261027-TEST';
  const profileId = 1;
  const summary: ActivitySummary = {
    version: 1,
    review_version: 1,
    available: true,
    review_state: 'partial',
    coverage_scope: 'recorded_chunks',
    media_generation: '1',
    source_version: 'v1',
    movements: [],
    unassessed: [
      { chunk_id: 1, clock: 'media', start_secs: 10, end_secs: 20, reason: 'target_not_visible' },
      { chunk_id: 2, clock: 'media', start_secs: 20, end_secs: 30, reason: 'target_not_visible_sensor_active' },
    ],
    reviews: [],
  };
  const client = new QueryClient({ defaultOptions: { queries: { gcTime: Infinity } } });
  client.setQueryData(['activity-summary', profileId, sessionId], summary);
  const markup = renderToStaticMarkup(
    createElement(QueryClientProvider, { client }, createElement(ActivitySummaryPanel, { sessionId, profileId })),
  );
  client.clear();

  expect(markup).toContain('10.00–20.00s · Target athlete out of camera view</li>');
  expect(markup).toContain('20.00–30.00s · Target athlete out of camera view (sensor movement detected)');
});
