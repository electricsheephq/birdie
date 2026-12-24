import { useEffect, useRef, useState, type ReactNode } from 'react';
import { ApiFailure } from '../api/client';
import { useBoard, useBoardSearch, useJob } from '../api/hooks';
import type { BoardSearch, Decision, Job, JobState, Post } from '../api/types';
import { Loading, Skeleton } from '../components/Signal';
import { InstallCommand, TextField } from '../ds';
import { labelOf, writer } from '../lib/agents';
import { href } from '../lib/router';
import { ago, useNow } from '../lib/time';

// What needs somebody comes first.
const ORDER: JobState[] = ['waiting', 'running', 'ready', 'done', 'dropped'];
const FINISHED: JobState[] = ['done', 'dropped'];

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

  useEffect(() => {
    const t = setTimeout(() => setQ(text.trim()), 250);
    return () => clearTimeout(t);
  }, [text]);

  // A card opens at its top; going back returns to the row you came from.
  useEffect(() => {
    if (job) {
      window.scrollTo(0, 0);
      document.getElementById('board-back')?.focus({ preventScroll: true });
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
        {!q && (
          <button type="button" className="ghost-button" aria-pressed={finished} onClick={() => setFinished((v) => !v)}>
            {finished ? 'Hide finished' : 'Show finished'}
          </button>
        )}
      </div>
      {q ? <Results q={q} /> : <Groups finished={finished} />}
    </>
  );
}

function Groups({ finished }: { finished: boolean }) {
  const board = useBoard(ORDER);
  const now = useNow();
  if (!board.data) return <Pending error={board.error} what="the board" />;
  const all = board.data.filter((g) => g.jobs.length);
  const groups = finished ? all : all.filter((g) => !FINISHED.includes(g.state));
  if (all.length && !groups.length) {
    return (
      <section className="panel" aria-labelledby="empty-title">
        <h2 id="empty-title" className="panel-title">No open jobs</h2>
        <p className="panel-empty">Every job is finished. Show finished lists them.</p>
      </section>
    );
  }
  if (!all.length) {
    return (
      <section className="panel board-empty" aria-labelledby="empty-title">
        <h2 id="empty-title" className="panel-title">The board is empty</h2>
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
    </>
  );
}

function Results({ q }: { q: string }) {
  const search = useBoardSearch(q);
  const now = useNow();
  if (!search.data) return <Pending error={search.error} what="the results" />;
  const { matches, more } = search.data;
  const n = matches.length + (more ?? 0);
  return (
    <section className="panel" aria-labelledby="results-title">
      <h2 id="results-title" className="panel-title" aria-live="polite">
        {n ? n + (n === 1 ? ' job found' : ' jobs found') : 'Nothing found'}
      </h2>
      {!n && <p className="panel-empty">No card, post or decision has all of these words. Finished jobs were searched too.</p>}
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
  if (hit.decision) return <p>In decision D{hit.decision.number} by {writer(hit.decision.who)}. Open the job to read it whole.</p>;
  if (hit.where === 'card' && firstWord([job.title, ...(job.waits_for ?? [])].join(' '), q) >= 0) return null; // The row shows it already.
  return (
    <p className="board-clip">
      {hit.post ? (hit.post.auto ? 'In a change by ' : 'In a post by ') + writer(hit.post.by) : 'On the card'}: {around(hit.post?.text ?? hit.text ?? '', q)}
    </p>
  );
}

function firstWord(text: string, q: string): number {
  return text.toLowerCase().indexOf(q.toLowerCase().split(/\s+/)[0]);
}

/** text from shortly before the first word of q, so the match isn't cut off. */
function around(text: string, q: string): string {
  const at = firstWord(text, q);
  return at > 50 ? '…' + text.slice(at - 40) : text;
}

function StateChip({ state }: { state: JobState }) {
  return <span className={'chip chip-' + STATES[state].tone}>{STATES[state].title}</span>;
}

/** The owner role, who holds it, and whether that agent is running now. */
function Owner({ job: j }: { job: Job }) {
  const h = j.holder;
  return (
    <span className="board-owner">
      <span className="board-role">@{j.owner}</span>
      {h ? (
        <span className="state">
          <span aria-hidden="true" className={'state-mark state-' + (h.here ? 'live' : 'stopped')} />
          <span>
            {labelOf(h.agent)}
            {h.session_name && ' · ' + h.session_name}
            {h.here ? ', here now' : ', not running'}
          </span>
        </span>
      ) : (
        <span className="error-text">nobody has this role</span>
      )}
    </span>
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
  const [all, setAll] = useState(false);
  const query = useJob(number, all);
  const now = useNow();
  const back = <a id="board-back" className="board-back" href={href.board}>← All jobs</a>;
  if (!query.data) {
    const gone = query.error instanceof ApiFailure && query.error.status === 404;
    return (
      <>
        {back}
        {gone ? (
          <section className="panel">
            <h1 className="panel-title">That job isn't on the board</h1>
            <p className="panel-empty">There is no job {number}. All jobs shows the ones there are.</p>
          </section>
        ) : (
          <Pending error={query.error} what="the job" />
        )}
      </>
    );
  }
  const { job: j, older } = query.data;
  const decisions = query.data.decisions ?? [];
  const posts = query.data.posts ?? [];
  return (
    <>
      {back}
      <section className="panel board-card" aria-labelledby="job-title">
        <div className="board-card-head">
          <StateChip state={j.state} />
          <span className="board-number">Job {j.number}</span>
          <span className="board-number">changed {ago(j.updated_at, now)}</span>
        </div>
        <h1 id="job-title" className="board-title">{j.title}</h1>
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
            <PostItem key={p.number} p={p} now={now} />
          ))}
        </ol>
        {!!older && (
          <button type="button" className="ghost-button board-older" disabled={query.isFetching && all} onClick={() => setAll(true)}>
            Show {older} older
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

function PostItem({ p, now }: { p: Post; now: number }) {
  return (
    <li className={'board-entry' + (p.auto ? ' is-auto' : '')}>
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
  if (address.startsWith('https://') && URL.canParse(address)) {
    // The parsed address, so what you read is where it goes.
    const url = new URL(address).href;
    return <a href={url} target="_blank" rel="noreferrer noopener">{url}</a>;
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
