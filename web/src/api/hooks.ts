import { QueryCache, QueryClient, useQuery } from '@tanstack/react-query';
import { useEffect } from 'react';
import { connection } from '../lib/connection';
import { ApiFailure, api } from './client';
import type { JobState } from './types';
import { learnLabels } from '../lib/agents';

export const queryClient = new QueryClient({
  queryCache: new QueryCache(),
  defaultOptions: {
    queries: {
      // birdie is on this machine, so it answers without a network too.
      networkMode: 'always',
      // Keep showing what we had while birdie is away; the banner says it's stale.
      retry: (count, err) => !(err instanceof ApiFailure && err.status >= 400 && err.status < 500) && count < 2,
      retryDelay: (n) => Math.min(1000 * 2 ** n, 8000),
      staleTime: 2000,
      refetchOnWindowFocus: true,
    },
  },
});

export const keys = {
  overview: ['overview'] as const,
  messages: ['messages'] as const,
  threads: ['threads'] as const,
  thread: (id: string) => ['thread', id] as const,
  tools: ['tools'] as const,
};

export function useOverview() {
  const q = useQuery({ queryKey: keys.overview, queryFn: api.overview, refetchInterval: 15000 });
  const address = q.data?.address;
  useEffect(() => {
    if (address) connection.setAddress(address);
  }, [address]);
  if (q.data) learnLabels(q.data.agents);
  return q;
}

export function useRecentMessages() {
  return useQuery({ queryKey: keys.messages, queryFn: () => api.messages(20), refetchInterval: 30000 });
}

export function useThreads() {
  return useQuery({ queryKey: keys.threads, queryFn: () => api.threads(30), refetchInterval: 30000 });
}

export function useThread(id: string | undefined) {
  return useQuery({
    queryKey: keys.thread(id || ''),
    queryFn: () => api.thread(id || ''),
    enabled: !!id,
    retry: (count, err) => !(err instanceof ApiFailure && err.status === 404) && count < 2,
  });
}

export function useTools(enabled: boolean) {
  return useQuery({ queryKey: keys.tools, queryFn: api.tools, enabled, staleTime: 60000 });
}

// The event stream carries messages and sessions, not board changes, so the board is asked again.
const BOARD_REFETCH = 15000;
/** Older than this, what the board shows may be wrong: three refreshes in a row brought nothing. */
export const BOARD_OLD = 3 * BOARD_REFETCH;

// What needs somebody comes first.
const OPEN: JobState[] = ['waiting', 'running', 'ready'];
export const FINISHED: JobState[] = ['done', 'dropped'];

/** Each state is a list of its own, so a job that has waited long isn't cut off behind newer ones. */
async function lists(states: JobState[]) {
  const got = await Promise.all(states.map(api.board));
  return states.map((state, i) => ({ state, ...got[i] }));
}

/** The open jobs. The finished ones come too when asked for, or when nothing is open. */
export function useBoard(finished: boolean, enabled: boolean) {
  return useQuery({
    queryKey: ['board', 'list', finished],
    queryFn: async () => {
      if (finished) return lists([...OPEN, ...FINISHED]);
      const open = await lists(OPEN);
      return open.some((g) => g.jobs.length) ? open : [...open, ...(await lists(FINISHED))];
    },
    enabled,
    refetchInterval: BOARD_REFETCH,
  });
}

export function useBoardSearch(q: string) {
  return useQuery({
    queryKey: ['board', 'search', q],
    queryFn: () => api.searchBoard(q),
    enabled: !!q,
    refetchInterval: BOARD_REFETCH,
  });
}

export function useJob(number: string, all: boolean, enabled: boolean) {
  return useQuery({
    queryKey: ['board', 'job', number, all],
    queryFn: () => api.job(number, all),
    enabled,
    refetchInterval: BOARD_REFETCH,
  });
}
