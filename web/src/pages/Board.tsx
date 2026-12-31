import { useEffect, useRef, useState, type ReactNode } from 'react';
import { ApiFailure } from '../api/client';
import { BOARD_OLD, FINISHED, useBoard, useBoardSearch, useJob } from '../api/hooks';
import type { BoardSearch, Decision, Job, JobState, Post } from '../api/types';
import { Loading, Skeleton } from '../components/Signal';
import { InstallCommand, TextField } from '../ds';
import { labelOf, writer } from '../lib/agents';
import { href } from '../lib/router';
import { ago, clock, useNow } from '../lib/time';

const STATES: Record<JobState, { title: string; hint: string; tone: string }> = {
  waiting: { title: 'Waiting', hint: "Can't go on until something happens or somebody answers.", tone: 'attention' },
  running: { title: 'Running', hint: 'Being worked on.', tone: 'answered' },
  ready: { title: 'Ready', hint: 'Not started yet.', tone: 'pending' },
  done: { title: 'Done', hint: 'Finished, with a link to the result.', tone: 'done' },
  dropped: { title: 'Dropped', hint: "Won't be done.", tone: 'done' },
};

/** The list at #/board, and one job's card at #/board/NUMBER. The search stays while you look at a card. */
export function BoardPage({ job }: { job?: string }) {
  const [text, setText] = useState('');
  const [q, setQ] = useState('');
  const [finished, setFinished] = useState(false);
  const last = useRef<string>();
  const typed = text.trim();

  useEffect(() => {
    const t = setTimeout(() => setQ(typed), 250);
    return () => clearTimeout(t);
  }, [typed]);

  // A card opens at its top; going back returns to the row you came from.
  useEffect(() => {
    if (job) {
      window.scrollTo(0, 0);
    } else if (last.current) {
      document.getElementById('job-' + last.current)?.focus();
    }
    last.current = job;
  }, [job]);

  if (job) return <Card key={job} number={job} />;
  return (
    <>
      <div className="page-head">
        <h1 className="page-title">Board</h1>
        <p className="page-lede">What your agents are working on, what is stuck, and what was decided.</p>
      </div>
      <div className="board-tools">
        <TextField label="Search the board" type="search" value={text} onChange={(e) => setText(e.target.value)} />
        {!typed && (
          <button type="button" className="ghost-button" onClick={() => setFinished((v) => !v)}>
            {finished ? 'Hide finished' : 'Show finished'}
          </button>
        )}
      </div>
      {typed ? <Results q={typed === q ? q : ''} /> : <Groups finished={finished} />}
    </>
  );
}

function Groups({ finished }: { finished: boolean }) {
  const open = useBoard(false, !finished);
  const every = useBoard(true, finished);
  const asked = finished ? every : open;
  // The open jobs stay while the finished ones load.
  const board = finished && every.data ? every : open;
  const now = useNow();
  if (!board.data) return <Pending error={asked.error} what="the board" />;
  const all = board.data.filter((g) => g.jobs.length);
  const groups = finished ? all : all.filter((g) => !FINISHED.includes(g.state));
  const old = <Old asked={asked} at={board.dataUpdatedAt} now={now} />;
  if (all.length && !groups.length) {
    return (
      <section className="panel" aria-labelledby="empty-title">
        <h2 id="empty-title" className="panel-title">No open jobs</h2>
        {old}
        <p className="panel-empty">Every job is finished. Show finished lists them.</p>
      </section>
    );
  }
  if (!all.length) {
    return (
      <section className="panel board-empty" aria-labelledby="empty-title">
        <h2 id="empty-title" className="panel-title">The board is empty</h2>
        {old}
        <p>
          Agents put their jobs here. Each job belongs to a role, such as <span className="mono">docs</span>. First give a role to one of your agents,
          in a terminal on this machine. Use the agent's name and session from the Agents page:
        </p>
        <InstallCommand command="birdie role set docs AGENT/SESSION" />
        <p>Then ask that agent to open a job on birdie's board.</p>
      </section>
    );
  }
  return (
    <>
      {old}
      {groups.map((g) => (
        <section key={g.state} className="panel" aria-labelledby={'group-' + g.state}>
          <h2 id={'group-' + g.state} className="panel-title">
            {STATES[g.state].title}{' '}
            <span className={g.state === 'waiting' ? 'chip chip-attention' : 'board-number'}>{g.jobs.length + (g.more ?? 0)}</span>
          </h2>
          <p className="board-hint">{STATES[g.state].hint}</p>
          <ul className="board-list">
            {g.jobs.map((j) => (
              <Row key={j.number} job={j} now={now} />
            ))}
          </ul>
          <More n={g.more}>Search finds them.</More>
        </section>
      ))}
      {finished && !every.data && <Pending error={every.error} what="the finished jobs" />}
    </>
  );
}

/** Results for q, or none yet while q is empty because somebody is still typing. */
function Results({ q }: { q: string }) {
  const search = useBoardSearch(q);
  const now = useNow();
  const { matches = [], more } = search.data ?? {};
  const n = matches.length + (more ?? 0);
  return (
    <section className="panel" aria-labelledby="results-title">
      <h2 id="results-title" className="panel-title" aria-live="polite">
        {search.data ? (n ? n + (n === 1 ? ' job found' : ' jobs found') : 'Nothing found') : search.error ? "Couldn't search" : 'Searching'}
      </h2>
      {!search.data && search.error && <p className="panel-empty">{search.error.message}</p>}
      {search.data && <Old asked={search} at={search.dataUpdatedAt} now={now} />}
      {search.data && !n && <p className="panel-empty">No card, post or decision has all of these words. Finished jobs were searched too.</p>}
      <ul className="board-list">
        {matches.map((m) => (
          <Row key={m.job.number} job={m.job} now={now} state>
            {m.hits.map((h, i) => (
              <Hit key={i} job={m.job} hit={h} q={q} />
            ))}
            {!!m.more && <p>and {m.more} more in this job</p>}
          </Row>
        ))}
      </ul>
      <More n={more}>Add a word to narrow it down.</More>
    </section>
  );
}

function More({ n, children }: { n?: number; children: ReactNode }) {
  if (!n) return null;
  return (
    <p className="panel-empty">
      {n} more {n === 1 ? "job isn't" : "jobs aren't"} shown. {children}
    </p>
  );
}

function Row({ job: j, now, state, children }: { job: Job; now: number; state?: boolean; children?: ReactNode }) {
  return (
    <li className="board-row">
      <span className="board-number">{j.number}</span>
      <div className="board-row-body">
        <a id={'job-' + j.number} className="board-row-title" href={href.job(j.number)}>{j.title}</a>
        {!!j.waits_for?.length && (
          <p className="board-clip">
            <strong>Waits for:</strong> {j.waits_for.join('; ')}
          </p>
        )}
        {j.stands && <p className="board-clip muted">{j.stands}</p>}
        {children && <div className="board-hits">{children}</div>}
      </div>
      <div className="board-row-side">
        {state && <StateChip state={j.state} />}
        <Owner job={j} />
        <span className="muted">changed {ago(j.updated_at, now)}</span>
      </div>
    </li>
  );
}

/** Where a search matched. A decision is only named: a part of it can say the opposite of the whole. */
function Hit({ job, hit, q }: { job: Job; hit: BoardSearch['matches'][number]['hits'][number]; q: string }) {
  const d = hit.decision;
  if (d) {
    return (
      <p>
        In decision D{d.number} by {writer(d.who)}{!!d.replaced_by && ', replaced by D' + d.replaced_by}. Open the job to read it whole.
      </p>
    );
  }
  let words = q.toLowerCase().split(/\s+/);
  if (!hit.post) {
    // The row shows the title whole, and at least this much of what the job waits for.
    const row = (job.title + ' ' + (job.waits_for ?? []).join('; ').slice(0, 50)).toLowerCase();
    words = words.filter((w) => !row.includes(w));
    if (!words.length) return null;
  }
  return (
    <p>
      {hit.post ? (hit.post.auto ? 'In a change by ' : 'In a post by ') + writer(hit.post.by) : 'On the card'}: {around(hit.post?.text ?? hit.text ?? '', words)}
    </p>
  );
}

/** The parts of text around each word, so every match shows. */
function around(text: string, words: string[]): string {
  const lower = text.toLowerCase();
  let out = '';
  let end = 0;
  for (const at of words.map((w) => lower.indexOf(w)).sort((a, b) => a - b)) {
    const from = Math.max(end, at - 40);
    const to = Math.max(end, at + 80);
    out += (from > end ? '…' : '') + text.slice(from, to);
    end = to;
  }
  return end < text.length ? out + '…' : out;
}

function StateChip({ state }: { state: JobState }) {
  return <span className={'chip chip-' + STATES[state].tone}>{STATES[state].title}</span>;
}

/** The owner role, who holds it, and whether that agent is running now. */
function Owner({ job: j }: { job: Job }) {
  const h = j.holder;
  // Without a session, birdie starts it for each message.
  const starts = h?.here && !h.session;
  return (
    <span className="board-owner">
      <span className="board-role">@{j.owner}</span>
      {h ? (
        <span className="state">
          <span aria-hidden="true" className={'state-mark state-' + (starts ? 'idle' : h.here ? 'live' : 'stopped')} />
          <span>
            {labelOf(h.agent)}
            {h.session_name && ' · ' + h.session_name}
            {starts ? ', starts when messaged' : h.here ? ', here now' : ', not running'}
          </span>
        </span>
      ) : (
        <span className="error-text">nobody has this role</span>
      )}
    </span>
  );
}

/** Says that what's on screen, from at, is old: the last try to refresh it failed, or none has
 *  finished for a while. A request can also hang, for example when other tabs use up the browser's
 *  connections, and then it never fails. */
function Old({ asked, at, now }: { asked: { error: Error | null; failureReason: Error | null }; at: number; now: number }) {
  const failed = asked.error || asked.failureReason;
  if (!failed && now - at < BOARD_OLD) return null;
  return (
    <p className="board-old" role="status">
      <strong>What you see is old,</strong> from {clock(new Date(at).toISOString(), now)}. {failed ? 'Refreshing it failed.' : 'There is no answer yet.'} This page keeps trying.
    </p>
  );
}

function Pending({ error, what }: { error: Error | null; what: string }) {
  if (error) {
    return (
      <section className="panel">
        <h2 className="panel-title">Couldn't load {what}</h2>
        <p className="panel-empty">{error.message}</p>
      </section>
    );
  }
  return (
    <div className="panel">
      <Loading label={'Loading ' + what} />
      <Skeleton rows={4} icon={false} />
    </div>
  );
}

function Card({ number }: { number: string }) {
  // Set by "Show older": the last post that was on the page then.
  const [lastShown, setLastShown] = useState<number>();
  const all = lastShown !== undefined;
  const latest = useJob(number, false, !all);
  const whole = useJob(number, true, all);
  const asked = all ? whole : latest;
  // The latest posts stay while the older ones load.
  const { data, dataUpdatedAt } = all && whole.data ? whole : latest;
  const now = useNow();
  const posts = data?.posts ?? [];
  const firstOlder = all && whole.data ? posts.find((p) => p.number < lastShown)?.number : undefined;

  // What you clicked is gone by now, so the keyboard goes to what came for it.
  const title = useRef<HTMLHeadingElement>(null);
  const shows = data ? 'job' : asked.error ? 'error' : '';
  useEffect(() => {
    if (document.activeElement === document.body) title.current?.focus({ preventScroll: true });
  }, [shows]);
  useEffect(() => {
    if (firstOlder && document.activeElement === document.body) document.getElementById('post-' + firstOlder)?.focus();
  }, [firstOlder]);

  const back = <a className="board-back" href={href.board}>← All jobs</a>;
  if (!data) {
    const gone = asked.error instanceof ApiFailure && asked.error.status === 404;
    return (
      <>
        {back}
        {asked.error ? (
          <section className="panel">
            <h1 ref={title} tabIndex={-1} className="panel-title">{gone ? "That job isn't on the board" : "Couldn't load the job"}</h1>
            <p className="panel-empty">{gone ? 'There is no job ' + number + '. All jobs shows the ones there are.' : asked.error.message}</p>
          </section>
        ) : (
          <Pending error={null} what="the job" />
        )}
      </>
    );
  }
  const { job: j, older } = data;
  const decisions = data.decisions ?? [];
  return (
    <>
      {back}
      <Old asked={asked} at={dataUpdatedAt} now={now} />
      <section className="panel board-card" aria-labelledby="job-title">
        <div className="board-card-head">
          <StateChip state={j.state} />
          <span className="board-number">Job {j.number}</span>
          <span className="board-number">changed {ago(j.updated_at, now)}</span>
        </div>
        <h1 ref={title} id="job-title" tabIndex={-1} className="board-title">{j.title}</h1>
        <dl className="board-facts">
          {!!j.waits_for?.length && (
            <Fact name="Waits for">
              <ul>{j.waits_for.map((w, i) => <li key={i}>{w}</li>)}</ul>
            </Fact>
          )}
          {j.stands && (
            <Fact name="Where it stands">
              {j.stands}
              {j.stands_by && <span className="board-by">{writer(j.stands_by)}, {ago(j.stands_at, now)}</span>}
            </Fact>
          )}
          {j.next && <Fact name="Next">{j.next}</Fact>}
          <Fact name="Done when">{j.done_when}</Fact>
          <Fact name="Owner"><Owner job={j} /></Fact>
          {j.target && <Fact name="About">{j.target}</Fact>}
          {!!j.links?.length && (
            <Fact name="Links">
              <ul>
                {j.links.map((l) => (
                  <li key={l.kind + l.address} className="board-link">
                    <span className="board-number">{l.kind}</span> <Address address={l.address} />
                  </li>
                ))}
              </ul>
            </Fact>
          )}
          <Fact name="Opened by">{writer(j.opened_by)}, {ago(j.created_at, now)}</Fact>
        </dl>
      </section>

      <section className="panel" aria-labelledby="decisions-title">
        <h2 id="decisions-title" className="panel-title">Decisions</h2>
        {!decisions.length && <p className="panel-empty">Nothing was decided yet.</p>}
        <ol className="board-list">
          {decisions.map((d) => (
            <DecisionItem key={d.number} d={d} now={now} />
          ))}
        </ol>
      </section>

      <section className="panel" aria-labelledby="posts-title">
        <h2 id="posts-title" className="panel-title">Posts</h2>
        <ol className="board-list">
          {posts.map((p) => (
            <PostItem key={p.number} p={p} now={now} target={p.number === firstOlder} />
          ))}
        </ol>
        {!!older && (
          <button type="button" className="ghost-button board-older" disabled={all} onClick={() => setLastShown(posts[posts.length - 1].number)}>
            {all ? 'Loading' : 'Show'} {older} older
          </button>
        )}
      </section>
    </>
  );
}

function Fact({ name, children }: { name: string; children: ReactNode }) {
  return (
    <div>
      <dt>{name}</dt>
      <dd>{children}</dd>
    </div>
  );
}

function DecisionItem({ d, now }: { d: Decision; now: number }) {
  return (
    <li className={'board-entry' + (d.replaced_by ? ' is-replaced' : '')}>
      <p className="board-entry-head">
        <strong>{writer(d.who)}</strong> decided {ago(d.said_at, now)} · D{d.number}
        {!!d.replaces && ', replaces D' + d.replaces}
        {!!d.replaced_by && ' · '}
        {!!d.replaced_by && <span className="chip chip-pending">No longer holds: replaced by D{d.replaced_by}</span>}
      </p>
      <p className="board-text">{d.text}</p>
      {d.target && <p className="board-text"><strong>About:</strong> {d.target}</p>}
      {d.conditions && <p className="board-text"><strong>Only if:</strong> {d.conditions}</p>}
      {d.not_approved && <p className="board-text"><strong>Not approved:</strong> {d.not_approved}</p>}
      {d.message_id && (
        <p className="board-entry-head">
          recorded by {writer(d.recorded_by)} from <a href={href.thread(d.message_id)}>this message</a>
        </p>
      )}
    </li>
  );
}

function PostItem({ p, now, target }: { p: Post; now: number; target: boolean }) {
  return (
    <li id={'post-' + p.number} tabIndex={target ? -1 : undefined} className={'board-entry' + (p.auto ? ' is-auto' : '')}>
      <p className="board-entry-head">
        {p.auto ? 'birdie noted a change by ' + writer(p.by) : <strong>{writer(p.by)}</strong>} · {ago(p.at, now)}
      </p>
      <p className="board-text">{p.text}</p>
    </li>
  );
}

/** An https address is a link, a path is text to copy, and anything else is only text. */
function Address({ address }: { address: string }) {
  const [copied, setCopied] = useState('Copy');
  const url = URL.canParse(address) ? new URL(address) : null;
  // A name before the host can pass for the host, so such an address is no link.
  if (url?.protocol === 'https:' && !url.username && !url.password) {
    // The parsed address, so what you read is where it goes.
    return <a href={url.href} target="_blank" rel="noreferrer noopener">{url.href}</a>;
  }
  if (!address.startsWith('/')) return <span className="mono">{address}</span>;
  const copy = () => navigator.clipboard.writeText(address).then(() => setCopied('Copied'), () => setCopied('Select to copy'));
  return (
    <>
      <code className="mono">{address}</code>{' '}
      <button type="button" className="link-button" aria-label={copied + ' ' + address} onClick={copy}>{copied}</button>
    </>
  );
}
