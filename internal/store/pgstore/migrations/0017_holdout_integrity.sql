-- WI-21c, INT-6, INT-9, SEC-1: the database refuses the holdout states a compromised runtime credential could
-- otherwise write, and bounds the blob-set file count.
--
-- These triggers mirror holdout.CheckAppendOnly and holdout.CheckStorable for statements that bypass the Go store.
-- They enforce consistency, not authorship: a credential that can INSERT a review can still write an approving one
-- under any principal. See docs/design/holdouts.md (Revisions for WI-21c) for what that leaves open.

-- A revision's status moves only along the transitions holdout.legalTransition allows, and leaving proposed needs the
-- review row that justifies it. The key never changes and a row is born proposed. Messages are static: no values.
CREATE FUNCTION holdout_status_guard() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    v text;
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.status <> 'proposed' THEN
            RAISE EXCEPTION 'holdout revision status: a revision is born proposed' USING ERRCODE = 'restrict_violation';
        END IF;
        RETURN NEW;
    END IF;
    IF NEW.repo IS DISTINCT FROM OLD.repo OR NEW.issue IS DISTINCT FROM OLD.issue
       OR NEW.revision IS DISTINCT FROM OLD.revision THEN
        RAISE EXCEPTION 'holdout revision status: the revision key is fixed' USING ERRCODE = 'restrict_violation';
    END IF;
    IF NEW.status = OLD.status THEN
        RETURN NEW;
    END IF;
    IF OLD.status = 'proposed' AND NEW.status IN ('active', 'rejected') THEN
        SELECT verdict INTO v FROM holdout_reviews
            WHERE repo = NEW.repo AND issue = NEW.issue AND revision = NEW.revision;
        IF (NEW.status = 'active' AND v IS NOT DISTINCT FROM 'approve')
           OR (NEW.status = 'rejected' AND v IS NOT DISTINCT FROM 'reject') THEN
            RETURN NEW;
        END IF;
    ELSIF OLD.status = 'active' AND NEW.status IN ('stale', 'frozen-after-failure', 'superseded') THEN
        RETURN NEW;
    ELSIF OLD.status IN ('stale', 'frozen-after-failure') AND NEW.status = 'superseded' THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'holdout revision status: transition not allowed' USING ERRCODE = 'restrict_violation';
END
$$;

-- An outcome is never recorded for a released attempt, a pass names no failed scenario, and a pass is recorded only
-- on the run's last attempt (a fenced attempt may still report a failure). Mirrors holdout.CheckAppendOnly.
CREATE FUNCTION holdout_outcome_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM holdout_releases WHERE run_id = NEW.run_id AND number = NEW.number) THEN
        RAISE EXCEPTION 'holdout outcome: the attempt was released' USING ERRCODE = 'restrict_violation';
    END IF;
    IF NEW.passed THEN
        IF cardinality(NEW.failed_scenarios) > 0 THEN
            RAISE EXCEPTION 'holdout outcome: a pass names a failed scenario' USING ERRCODE = 'restrict_violation';
        END IF;
        IF EXISTS (SELECT 1 FROM holdout_attempts WHERE run_id = NEW.run_id AND number > NEW.number) THEN
            RAISE EXCEPTION 'holdout outcome: a pass on a fenced attempt' USING ERRCODE = 'restrict_violation';
        END IF;
    END IF;
    RETURN NEW;
END
$$;

-- Both run as the caller (SECURITY INVOKER): pin their search_path as 0001 does, so a caller-controlled schema or
-- temporary table cannot shadow the tables they read.
DO $$
BEGIN
    EXECUTE format('ALTER FUNCTION holdout_status_guard() SET search_path = %I, pg_temp', current_schema());
    EXECUTE format('ALTER FUNCTION holdout_outcome_guard() SET search_path = %I, pg_temp', current_schema());
END
$$;

CREATE TRIGGER holdout_revision_status_guard BEFORE INSERT OR UPDATE ON holdout_revision_status
    FOR EACH ROW EXECUTE FUNCTION holdout_status_guard();
CREATE TRIGGER holdout_outcomes_guard BEFORE INSERT ON holdout_outcomes
    FOR EACH ROW EXECUTE FUNCTION holdout_outcome_guard();
ALTER TABLE holdout_revision_status ENABLE ALWAYS TRIGGER holdout_revision_status_guard;
ALTER TABLE holdout_outcomes ENABLE ALWAYS TRIGGER holdout_outcomes_guard;

-- 1024 equals holdout.MaxFiles. The constraint is validated, not NOT VALID: a blob set that already holds
-- file_count > 1024 (possible only through a forged runtime-role insert) makes this migration fail with 23514, and
-- the operator must delete that set before upgrading. The read path also fails closed on a count above the bound,
-- which covers a constraint the owner later drops or alters.
ALTER TABLE holdout_blob_sets ADD CONSTRAINT holdout_blob_sets_file_count_max CHECK (file_count <= 1024);

-- 4194304 equals holdout.MaxFileBytes. Validated as well: a blob file already larger than that (possible only
-- through a forged runtime-role insert) makes this migration fail with 23514, and the operator must delete its set
-- before upgrading. The read path also fails closed on file and bundle sizes above the bounds, which covers a
-- constraint the owner later drops or alters.
ALTER TABLE holdout_blob_files ADD CONSTRAINT holdout_blob_files_bytes_max CHECK (octet_length(bytes) <= 4194304);

-- 4096 equals holdout.MaxPathBytes (pathglob's maxPathLen). Validated: a blob file with a longer path (possible only
-- through a forged runtime-role insert) makes this migration fail with 23514, and the operator must delete its set
-- before upgrading. The read path also fails closed on a longer path, which covers a constraint the owner later
-- drops or alters.
ALTER TABLE holdout_blob_files ADD CONSTRAINT holdout_blob_files_path_max CHECK (octet_length(path) <= 4096);

-- The kinds are the holdout.FileKind constants (test, fixture, assertion). Validated: a blob file of another kind
-- makes this migration fail with 23514, and the operator must delete its set before upgrading. The read path also
-- fails closed on any other kind, which covers a constraint the owner later drops or alters.
ALTER TABLE holdout_blob_files ADD CONSTRAINT holdout_blob_files_kind_valid CHECK (kind IN ('test', 'fixture', 'assertion'));
