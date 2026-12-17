/* OkCore jobs: a small thread-safe background job manager with bounded
 * Server-Sent-Events fan-out over pipes (Linux) or AF_UNIX stream
 * socketpairs (macOS). libc + POSIX threads only.
 * See docs/jobs.md for lifetime, cancellation and event-stream rules.
 */
#ifndef OK_JOBS_H
#define OK_JOBS_H

#include <stddef.h>

#ifdef __cplusplus
extern "C" {
#endif

/* Fixed limits. */
#define OK_JOBS_MAX_WORKERS 64        /* ok_jobs_new workers: 1..64 */
#define OK_JOBS_MAX_CAPACITY 65536    /* ok_jobs_new capacity: 1..65536 */
#define OK_JOBS_MAX_SUBSCRIBERS 16    /* concurrent ok_jobs_subscribe pipes */
#define OK_JOBS_MAX_KIND 63           /* kind/event name bytes, [A-Za-z0-9._:-] */
#define OK_JOBS_MAX_MESSAGE 255       /* progress message bytes (truncated) */
#define OK_JOBS_MAX_FRAME 4096        /* one SSE frame (== PIPE_BUF on Linux; SO_SNDLOWAT on macOS) */

typedef struct ok_jobs ok_jobs; /* manager: workers + queue + history + subscribers */
typedef struct ok_job ok_job;   /* handle passed to a running job; valid only inside fn */

/* Start `workers` threads (1..OK_JOBS_MAX_WORKERS) and a heartbeat thread.
 * `capacity` (1..OK_JOBS_MAX_CAPACITY) bounds unfinished (queued + running)
 * jobs and, separately, the number of finished jobs kept for ok_jobs_json.
 * Returns NULL with errno (EINVAL, ENOMEM, EAGAIN) and nothing leaked. */
ok_jobs *ok_jobs_new(unsigned workers, unsigned capacity);

/* Stop: reject new submits, cancel queued jobs (destroy(arg) runs, fn never
 * does), request cancellation of running jobs and join every thread, then
 * close all subscriber pipes (readers see EOF) and free everything. Blocks
 * until running jobs return. NULL is a no-op. Must not be called from a job
 * or concurrently with any other call on the same manager. */
void ok_jobs_free(ok_jobs *jobs);

/* Queue fn(job, arg). Returns the job id (> 0, increasing) or -1 with errno:
 * EINVAL (NULL fn, bad kind), EAGAIN (capacity unfinished jobs already),
 * ECANCELED (manager stopping), ENOMEM. On failure the caller still owns arg
 * and destroy is not called. On success destroy(arg) (if non-NULL) runs
 * exactly once: after fn returns, or instead of fn if cancelled while queued.
 * fn returns 0 for "done"; nonzero is "cancelled" if cancellation had been
 * requested, otherwise "failed". */
long long ok_jobs_submit(ok_jobs *jobs, const char *kind,
                         int (*fn)(ok_job *job, void *arg), void *arg,
                         void (*destroy)(void *arg));

/* Request cancellation. A queued job becomes "cancelled" before this returns
 * (its destroy runs on the calling thread); a running job is flagged and
 * must poll ok_job_cancelled (cooperative). Idempotent while unfinished.
 * Returns 0, or -1 with errno ENOENT (unknown/evicted id) or EALREADY
 * (already finished). */
int ok_jobs_cancel(ok_jobs *jobs, long long id);

/* For use inside fn only. */
int ok_job_cancelled(ok_job *job); /* 1 once cancel was requested or the manager is stopping */
void ok_job_progress(ok_job *job, unsigned done, unsigned total,
                     const char *message); /* NULL message keeps the previous one */
long long ok_job_id(ok_job *job);

/* Render JSON into out[cap] (NUL-terminated). id == 0: {"jobs":[...]} in id
 * order; id > 0: one object
 * {"id":N,"kind":"...","state":"queued|running|done|failed|cancelled",
 *  "done":N,"total":N,"message":"...","cancelling":true|false}
 * ("cancelling" is true once cancellation was requested for a job that is
 * still running, also by ok_jobs_free; false otherwise, including in every
 * final state).
 * Returns 0, or -1 with errno EINVAL, ENOENT (unknown/evicted id) or ENOSPC
 * (cap too small; out is set to "" when cap > 0). */
int ok_jobs_json(ok_jobs *jobs, long long id, char *out, size_t cap);

/* Open a subscriber and return a readable stream fd owned by the caller
 * (close it to unsubscribe): a pipe read end on Linux, or an AF_UNIX
 * SOCK_STREAM socketpair end on macOS (64 KiB buffer, SO_SNDLOWAT = 4096,
 * SO_NOSIGPIPE), accepted identically by read, poll, close and ok_res_sse.
 * The stream uses text/event-stream framing:
 * "id: N\nevent: NAME\ndata: JSON\n\n" frames, starting with an "event: ready"
 * frame, plus ": heartbeat\n\n" comments periodically. Every job change
 * publishes an "event: job" frame whose data is the ok_jobs_json object.
 * Event ids are monotonic across the manager. Writes never block and never
 * raise SIGPIPE: a reader that closed its end, or that lets the buffer fill,
 * is dropped (its write end is closed, so the reader drains then sees EOF).
 * Returns -1 with errno EAGAIN (OK_JOBS_MAX_SUBSCRIBERS already open),
 * ECANCELED (stopping), EINVAL, or a pipe(2)/socketpair(2) error. */
int ok_jobs_subscribe(ok_jobs *jobs);

/* Publish a custom event to every subscriber. event: 1..OK_JOBS_MAX_KIND
 * bytes of [A-Za-z0-9._:-]; json: one line (no CR/LF), not validated. The
 * whole frame must fit OK_JOBS_MAX_FRAME. Returns the number of subscribers
 * that received it (>= 0), or -1 with errno EINVAL or EMSGSIZE. */
int ok_jobs_publish(ok_jobs *jobs, const char *event, const char *json);

#ifdef __cplusplus
}
#endif

#endif /* OK_JOBS_H */
