-- 047_workflow_runs_survive_workflow_delete.sql
-- Deleting a user deletes their personal team, and with it the team's
-- workflow definitions. The runs of those workflows are history and must
-- survive like sessions do (046): detach them from the definition instead
-- of blocking the deletion.

ALTER TABLE workflow_runs ALTER COLUMN workflow_id DROP NOT NULL;
ALTER TABLE workflow_runs DROP CONSTRAINT fk_workflow_runs_workflow_id;
ALTER TABLE workflow_runs ADD CONSTRAINT fk_workflow_runs_workflow_id
    FOREIGN KEY (workflow_id) REFERENCES workflows(id) ON DELETE SET NULL;
