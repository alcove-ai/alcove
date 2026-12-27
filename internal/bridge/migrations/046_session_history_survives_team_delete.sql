-- 046_session_history_survives_team_delete.sql
-- Deleting a user deletes their personal team. The sessions and workflow
-- runs they submitted are history and must survive: detach them from the
-- team instead of blocking its deletion.

ALTER TABLE sessions ALTER COLUMN team_id DROP NOT NULL;
ALTER TABLE sessions DROP CONSTRAINT fk_sessions_team;
ALTER TABLE sessions ADD CONSTRAINT fk_sessions_team
    FOREIGN KEY (team_id) REFERENCES teams(id) ON DELETE SET NULL;

ALTER TABLE workflow_runs ALTER COLUMN team_id DROP NOT NULL;
ALTER TABLE workflow_runs DROP CONSTRAINT fk_workflow_runs_team;
ALTER TABLE workflow_runs ADD CONSTRAINT fk_workflow_runs_team
    FOREIGN KEY (team_id) REFERENCES teams(id) ON DELETE SET NULL;
