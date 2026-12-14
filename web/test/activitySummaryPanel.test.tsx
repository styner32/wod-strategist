import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import type { ActivitySummary } from '../../shared/activity';
import { ActivitySummaryPanel } from '../src/history/components/ActivitySummaryPanel';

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
