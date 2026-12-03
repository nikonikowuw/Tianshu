-- +goose Up
-- Separate general managed files from user avatar assets, snapshot uploader usernames on upload,
-- and break the bidirectional foreign-key cycle between users and files (users.avatar_file_id -> files.id
-- remains the sole unidirectional reference).

ALTER TABLE files
    ADD COLUMN IF NOT EXISTS purpose text NOT NULL DEFAULT 'general',
    ADD COLUMN IF NOT EXISTS uploader_username text NOT NULL DEFAULT '';

ALTER TABLE files DROP CONSTRAINT IF EXISTS ck_files_purpose;
ALTER TABLE files
    ADD CONSTRAINT ck_files_purpose
    CHECK (purpose IN ('general', 'avatar'));

UPDATE files
SET purpose = 'avatar'
WHERE object_key LIKE 'avatars/%';

UPDATE files AS f
SET uploader_username = u.username
FROM users AS u
WHERE f.uploader_id = u.id
  AND f.uploader_username = '';

ALTER TABLE files DROP CONSTRAINT IF EXISTS files_uploader_id_fkey;

CREATE INDEX IF NOT EXISTS idx_files_purpose_status_created_at
    ON files (purpose, status, created_at DESC, id DESC);

-- +goose Down
DROP INDEX IF EXISTS idx_files_purpose_status_created_at;

UPDATE files AS f
SET uploader_id = NULL
WHERE uploader_id IS NOT NULL
  AND NOT EXISTS (SELECT 1 FROM users AS u WHERE u.id = f.uploader_id);

ALTER TABLE files
    ADD CONSTRAINT files_uploader_id_fkey
    FOREIGN KEY (uploader_id) REFERENCES users(id) ON DELETE SET NULL;

ALTER TABLE files DROP CONSTRAINT IF EXISTS ck_files_purpose;
ALTER TABLE files
    DROP COLUMN IF EXISTS uploader_username,
    DROP COLUMN IF EXISTS purpose;
