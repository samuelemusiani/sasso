-- +goose Up
ALTER TABLE notifications ADD COLUMN channel text;
ALTER TABLE notifications ADD COLUMN attempts bigint NOT NULL DEFAULT 0;
ALTER TABLE notifications ALTER COLUMN attempts DROP DEFAULT;
ALTER TABLE notifications ADD COLUMN sent_at timestamp with time zone;

DELETE FROM notifications WHERE NOT email AND NOT telegram;

INSERT INTO notifications (created_at, updated_at, status, body, subject, email, telegram, user_id, channel, attempts)
SELECT created_at, updated_at, status, body, subject, false, true, user_id, 'telegram', 0
FROM notifications
WHERE email AND telegram;

UPDATE notifications SET channel = CASE WHEN email THEN 'email' ELSE 'telegram' END WHERE channel IS NULL;
UPDATE notifications SET sent_at = updated_at WHERE status = 'sent';

ALTER TABLE notifications DROP COLUMN email;
ALTER TABLE notifications DROP COLUMN telegram;
ALTER TABLE notifications ALTER COLUMN channel SET NOT NULL;

-- Pending notifications for all users (user_id 0) become one row per user,
-- following each user's own preference. Sent ones are dropped.
INSERT INTO notifications (created_at, updated_at, status, body, subject, user_id, channel, attempts)
SELECT n.created_at, n.updated_at, 'pending', n.body, n.subject, u.id, n.channel, 0
FROM notifications n
JOIN users u ON u.deleted_at IS NULL
JOIN realms r ON r.id = u.realm_id
JOIN settings s ON s.user_id = u.id
WHERE n.status = 'pending' AND n.user_id = 0
  AND NOT (r.name = 'Local' AND u.username = 'admin')
  AND (
    (n.channel = 'email' AND s.mail_global_ssh_keys_change_notification)
    OR (n.channel = 'telegram' AND s.telegram_global_ssh_keys_change_notification
      AND EXISTS (SELECT 1 FROM telegram_bots b WHERE b.user_id = u.id AND b.enabled))
  );

DELETE FROM notifications WHERE user_id = 0;
ALTER TABLE notifications ADD CONSTRAINT fk_users_notifications FOREIGN KEY (user_id) REFERENCES users (id);

CREATE INDEX idx_notifications_pending ON notifications (id) WHERE status = 'pending';
CREATE INDEX idx_notifications_sent_at ON notifications (sent_at);
