-- Durable per-subject scheduling state for the event loop (WI-10c). A subject is one forge object the loop keeps a
-- re-read for. wanted counts re-read requests, done is the last count a finished re-read covered, and allocated
-- counts the re-read work items ever created for it (their keys are derived from it, so never reused).
-- outstanding is the key of the queued or running re-read, or '' if there is none. The table is additive: nothing
-- else refers to it, and the runtime role gets no DELETE.
CREATE TABLE subject_sched (
    forge        text   NOT NULL CHECK (length(forge) BETWEEN 1 AND 32),
    repo         text   NOT NULL CHECK (length(repo) <= 32),
    subject_type text   NOT NULL CHECK (length(subject_type) BETWEEN 1 AND 32),
    subject_id   text   NOT NULL CHECK (length(subject_id) BETWEEN 1 AND 80),
    version      bigint NOT NULL CHECK (version >= 1),
    wanted       bigint NOT NULL CHECK (wanted >= 0),
    done         bigint NOT NULL CHECK (done >= 0 AND done <= wanted),
    allocated    bigint NOT NULL CHECK (allocated >= 0),
    outstanding  text   NOT NULL DEFAULT '' CHECK (length(outstanding) <= 256),
    PRIMARY KEY (forge, repo, subject_type, subject_id)
);
-- The repair scan's input, in byte order of the key so the scan can page through it with a cursor: subjects that
-- need a re-read and have none queued.
CREATE INDEX subject_sched_dirty ON subject_sched
    (forge COLLATE "C", repo COLLATE "C", subject_type COLLATE "C", subject_id COLLATE "C")
    WHERE wanted > done AND outstanding = '';
-- The scan's second arm: dirty subjects whose outstanding work item was parked (dead) without the hook clearing it. It
-- probes the subjects that have something outstanding, by that key, against their work item.
CREATE INDEX subject_sched_outstanding ON subject_sched (outstanding) WHERE wanted > done AND outstanding <> '';
