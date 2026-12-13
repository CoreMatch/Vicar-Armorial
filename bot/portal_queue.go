package bot

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/CoreMatch/Vicar/bridge"
	"github.com/CoreMatch/Vicar/bridgeapi"
)

const portalRequestsPerMinute = 5

const portalQueueSchema = `
CREATE TABLE IF NOT EXISTS portal_mention (id TEXT PRIMARY KEY, admitted INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS portal_queue (
	id TEXT PRIMARY KEY, sender TEXT NOT NULL, group_id TEXT NOT NULL, message_id TEXT NOT NULL,
	message_idx TEXT NOT NULL, reference TEXT NOT NULL, quoted INTEGER NOT NULL,
	destination TEXT NOT NULL, question TEXT NOT NULL, answer TEXT NOT NULL DEFAULT '',
	started INTEGER, running INTEGER NOT NULL DEFAULT 0, finished INTEGER
);
CREATE INDEX IF NOT EXISTS portal_queue_rate ON portal_queue (sender, started);
CREATE INDEX IF NOT EXISTS portal_queue_pending ON portal_queue (sender) WHERE finished IS NULL;
CREATE INDEX IF NOT EXISTS portal_queue_pending_group ON portal_queue (group_id) WHERE finished IS NULL;
CREATE TABLE IF NOT EXISTS portal_group_member (
	group_id TEXT NOT NULL, sender TEXT NOT NULL, label TEXT NOT NULL, name TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (group_id, sender)
);
CREATE TABLE IF NOT EXISTS portal_queue_state (
	id TEXT PRIMARY KEY, route TEXT NOT NULL DEFAULT '', generated INTEGER NOT NULL DEFAULT 0,
	delivery TEXT NOT NULL DEFAULT '', reference TEXT NOT NULL DEFAULT '', delivered INTEGER NOT NULL DEFAULT 0
);
INSERT OR IGNORE INTO portal_queue_state (id, delivery)
	SELECT id, CASE WHEN answer<>'' THEN 'sending' ELSE '' END FROM portal_queue WHERE finished IS NULL;
INSERT OR IGNORE INTO portal_mention (id, admitted)
	SELECT id, COALESCE(started, unixepoch()*1000) FROM portal_queue WHERE finished IS NULL;
UPDATE portal_queue SET running=0 WHERE running=1;
`

type portalJob struct {
	event                         bridge.Event
	id, destination, text, answer string
	route, delivery, replyRef     string
	generated                     bool
	delivered                     int64
}

func (p *portalChat) enqueue(event bridge.Event, destination, text string) error {
	identity, _ := json.Marshal([]string{p.adapter.Instance(), event.Group, event.ID})
	id := bridgeapi.Fingerprint(string(identity))
	sender := ""
	if event.Sender != "" {
		sender = bridgeapi.Fingerprint(p.adapter.Instance() + "\x00" + event.Sender)
	}
	question, mode := portalQuestion(text)
	name, change := portalNameChange(question)
	p.admission.Lock()
	defer p.admission.Unlock()
	route := portalRoute{Hint: "missing-question"}
	switch {
	case change && !event.Quoted && mode == ordinaryQuestion:
		normalized := portalDisplayName(name)
		if sender == "" || (normalized == "" && name != "") {
			route.Hint = "invalid-name"
		} else {
			route = portalRoute{ChangeName: true, Speaker: normalized}
		}
	case question != "":
		route = portalRoute{Topic: portalMainTopic}
		if event.Quoted || mode != ordinaryQuestion {
			ctx, cancel := context.WithTimeout(p.ctx, 2*time.Second)
			topics, err := p.topics.load(ctx, event.Group, time.Now())
			cancel()
			if err != nil {
				return err
			}
			route = selectPortalRoute(topics, event, id, sender, "", mode)
		}
		route.Speaker = portalDisplayName(event.SenderName)
		if route.Speaker == "" && route.Hint == "" {
			route.AccountLookup = event.Sender
		}
	}
	encoded, err := json.Marshal(route)
	if err != nil {
		return err
	}
	tx, err := p.db.BeginTx(p.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(p.ctx, `INSERT OR IGNORE INTO portal_queue
		(id,sender,group_id,message_id,message_idx,reference,quoted,destination,question)
		SELECT ?,?,?,?,?,?,?,?,? WHERE NOT EXISTS (SELECT 1 FROM portal_mention WHERE id=?)`,
		id, sender, event.Group, event.ID, event.MessageIndex, event.Reference, event.Quoted, destination, text, id)
	if err != nil {
		return err
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if inserted > 0 {
		if _, err := tx.ExecContext(p.ctx, "INSERT INTO portal_queue_state (id, route) VALUES (?, ?)", id, encoded); err != nil {
			return err
		}
		if _, err := tx.ExecContext(p.ctx, "INSERT INTO portal_mention (id, admitted) VALUES (?, ?)", id, time.Now().UnixMilli()); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if inserted > 0 && !event.Quoted && mode == ordinaryQuestion && !change && route.Topic == portalMainTopic {
		p.enqueueTopicShadow(event.Group, question)
	}
	return nil
}

func (p *portalChat) claim(now time.Time) (portalJob, error) {
	var job portalJob
	err := p.db.QueryRowContext(p.ctx, `UPDATE portal_queue SET running=1, started=COALESCE(started,?)
		WHERE rowid=(
			SELECT q.rowid FROM portal_queue q
			WHERE q.finished IS NULL AND q.running=0
			AND q.rowid=(SELECT MIN(head.rowid) FROM portal_queue head WHERE head.sender=q.sender AND head.finished IS NULL)
			AND q.rowid=(SELECT MIN(head.rowid) FROM portal_queue head WHERE head.group_id=q.group_id AND head.finished IS NULL)
			AND (q.started IS NOT NULL OR (
				SELECT COUNT(*) FROM portal_queue recent WHERE recent.sender=q.sender AND recent.started>?
			)<?)
			ORDER BY q.rowid LIMIT 1
		) RETURNING id,sender,group_id,message_id,message_idx,reference,quoted,destination,question,answer,
		COALESCE((SELECT route FROM portal_queue_state WHERE id=portal_queue.id),''),
		COALESCE((SELECT delivery FROM portal_queue_state WHERE id=portal_queue.id),''),
		COALESCE((SELECT reference FROM portal_queue_state WHERE id=portal_queue.id),''),
		COALESCE((SELECT generated FROM portal_queue_state WHERE id=portal_queue.id),0),
		COALESCE((SELECT delivered FROM portal_queue_state WHERE id=portal_queue.id),0)`,
		now.UnixMilli(), now.Add(-time.Minute).UnixMilli(), portalRequestsPerMinute,
	).Scan(&job.id, &job.event.Sender, &job.event.Group, &job.event.ID, &job.event.MessageIndex,
		&job.event.Reference, &job.event.Quoted, &job.destination, &job.text, &job.answer,
		&job.route, &job.delivery, &job.replyRef, &job.generated, &job.delivered)
	return job, err
}

func (p *portalChat) notifyQueue() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (p *portalChat) dispatch() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-p.ctx.Done():
			return
		case <-ticker.C:
		case <-p.wake:
		}
		for p.ctx.Err() == nil && len(p.slots) < cap(p.slots) {
			job, err := p.claim(time.Now())
			if err != nil {
				if !errors.Is(err, sql.ErrNoRows) && p.ctx.Err() == nil {
					slog.Warn("Could not claim a queued Portal Chat question", "error", err)
				}
				break
			}
			p.slots <- struct{}{}
			p.wg.Go(func() {
				retry := false
				defer func() {
					<-p.slots
					if !retry {
						p.notifyQueue()
					}
				}()
				if err := p.process(job); err != nil && p.ctx.Err() == nil {
					retry = true
					slog.Warn("Could not update a queued Portal Chat question", "error", err)
					if _, err := p.db.ExecContext(p.ctx, "UPDATE portal_queue SET running=0 WHERE id=?", job.id); err != nil {
						slog.Warn("Could not return Portal Chat question to the queue", "error", err)
					}
				}
			})
		}
	}
}

func (p *portalChat) finishJob(id string) error {
	tx, err := p.db.BeginTx(p.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(p.ctx, `UPDATE portal_queue SET finished=?, running=0,
		group_id='', message_id='', message_idx='', reference='', quoted=0, destination='', question='', answer=''
		WHERE id=?`, time.Now().UnixMilli(), id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(p.ctx, "DELETE FROM portal_queue_state WHERE id=?", id); err != nil {
		return err
	}
	return tx.Commit()
}

func (p *portalChat) expireQueue(now time.Time) error {
	tx, err := p.db.BeginTx(p.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	cutoff := now.Add(-portalTopicLifetime)
	if _, err := tx.ExecContext(p.ctx, `UPDATE portal_queue SET finished=?,
		group_id='', message_id='', message_idx='', reference='', quoted=0, destination='', question='', answer=''
		WHERE running=0 AND finished IS NULL
		AND EXISTS (SELECT 1 FROM portal_mention WHERE id=portal_queue.id AND admitted<=?)
		AND NOT EXISTS (SELECT 1 FROM portal_queue_state WHERE id=portal_queue.id AND delivered>?)`,
		now.UnixMilli(), cutoff.UnixMilli(), cutoff.UnixNano()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(p.ctx, `DELETE FROM portal_queue_state
		WHERE id IN (SELECT id FROM portal_queue WHERE finished IS NOT NULL)`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(p.ctx, "DELETE FROM portal_mention WHERE admitted<=?", cutoff.UnixMilli()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(p.ctx, "DELETE FROM portal_queue WHERE finished<=?", cutoff.UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}
