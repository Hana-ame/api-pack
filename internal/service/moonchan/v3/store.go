package v3

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

func (s *Server) listBoardThreads(
	ctx context.Context,
	bid uint64,
	page, pageSize, previewReplies int,
) ([]*ThreadDTO, bool, error) {
	if s.db == nil {
		return nil, false, ErrDBUnavailable
	}

	offset := (page - 1) * pageSize
	rows, err := s.db.QueryContext(ctx,
		`SELECT t.no, t.t, t.n, t.ts, t.id, t.p, t.txt, b.replynum
		 FROM board AS b
		 INNER JOIN thread AS t ON b.tid = t.no
		 WHERE b.bid = ? AND t.del >= 0
		 ORDER BY b.last DESC
		 LIMIT ? OFFSET ?`,
		bid, pageSize+1, offset,
	)
	if err != nil {
		return nil, false, fmt.Errorf("query board threads: %w", err)
	}
	defer rows.Close()

	threads := make([]*ThreadDTO, 0, pageSize)
	for rows.Next() {
		var dto ThreadDTO
		if err := rows.Scan(
			&dto.No, &dto.Title, &dto.Name, &dto.CreatedAt,
			&dto.AuthorID, &dto.Image, &dto.Content, &dto.ReplyCount,
		); err != nil {
			return nil, false, fmt.Errorf("scan board thread: %w", err)
		}
		if dto.ReplyCount < 0 {
			dto.ReplyCount = 0
		}
		threads = append(threads, &dto)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("iterate board threads: %w", err)
	}

	hasMore := false
	if len(threads) > pageSize {
		hasMore = true
		threads = threads[:pageSize]
	}

	if previewReplies > 0 && len(threads) > 0 {
		tids := make([]uint64, len(threads))
		for i, th := range threads {
			tids[i] = th.No
		}
		previews, err := s.batchPreviewReplies(ctx, tids, previewReplies)
		if err != nil {
			return nil, false, err
		}
		for _, th := range threads {
			th.Replies = previews[th.No]
		}
	}

	return threads, hasMore, nil
}

// batchPreviewReplies fetches up to limit latest replies for all given parent thread IDs
// in a single SQL query (eliminating N+1 queries).
func (s *Server) batchPreviewReplies(
	ctx context.Context,
	tids []uint64,
	limit int,
) (map[uint64][]*ThreadDTO, error) {
	result := make(map[uint64][]*ThreadDTO, len(tids))
	if len(tids) == 0 || limit <= 0 {
		return result, nil
	}

	placeholders := make([]string, len(tids))
	args := make([]any, 0, len(tids)+1)
	for i, tid := range tids {
		placeholders[i] = "?"
		args = append(args, tid)
	}
	args = append(args, limit)

	query := fmt.Sprintf(
		`SELECT no, r, t, n, ts, id, p, txt
		 FROM (
			SELECT no, r, t, n, ts, id, p, txt,
			       ROW_NUMBER() OVER (PARTITION BY r ORDER BY no DESC) AS rn
			FROM thread
			WHERE r IN (%s) AND del >= 0
		 ) AS ranked
		 WHERE rn <= ?
		 ORDER BY r ASC, no ASC`,
		strings.Join(placeholders, ","),
	)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query preview replies: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var dto ThreadDTO
		if err := rows.Scan(
			&dto.No, &dto.ParentNo, &dto.Title, &dto.Name,
			&dto.CreatedAt, &dto.AuthorID, &dto.Image, &dto.Content,
		); err != nil {
			return nil, fmt.Errorf("scan preview reply: %w", err)
		}
		result[dto.ParentNo] = append(result[dto.ParentNo], &dto)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate preview replies: %w", err)
	}

	return result, nil
}

func (s *Server) getThreadByNo(ctx context.Context, tid uint64) (*ThreadDTO, error) {
	if s.db == nil {
		return nil, ErrDBUnavailable
	}

	var dto ThreadDTO
	err := s.db.QueryRowContext(ctx,
		`SELECT no, r, t, n, ts, id, p, txt
		 FROM thread
		 WHERE no = ? AND del >= 0`,
		tid,
	).Scan(
		&dto.No, &dto.ParentNo, &dto.Title, &dto.Name,
		&dto.CreatedAt, &dto.AuthorID, &dto.Image, &dto.Content,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("query thread: %w", err)
	}

	// If this record is a reply, ensure its parent thread has not been deleted.
	if dto.ParentNo != 0 {
		var parentDel int8
		err := s.db.QueryRowContext(ctx,
			`SELECT del FROM thread WHERE no = ? AND del >= 0`,
			dto.ParentNo,
		).Scan(&parentDel)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, ErrNotFound
			}
			return nil, fmt.Errorf("verify parent thread: %w", err)
		}
		return &dto, nil
	}

	// Top-level thread: fetch non-negative reply count.
	var replyNum int
	err = s.db.QueryRowContext(ctx,
		`SELECT replynum FROM board WHERE tid = ? LIMIT 1`,
		dto.No,
	).Scan(&replyNum)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("query reply count: %w", err)
	}
	if replyNum < 0 {
		replyNum = 0
	}
	dto.ReplyCount = replyNum

	return &dto, nil
}

func (s *Server) getThreadWithReplies(
	ctx context.Context,
	tid uint64,
	page, pageSize int,
) (*ThreadDTO, bool, error) {
	thread, err := s.getThreadByNo(ctx, tid)
	if err != nil {
		return nil, false, err
	}

	if thread.ParentNo != 0 {
		thread.Replies = []*ThreadDTO{}
		return thread, false, nil
	}

	offset := (page - 1) * pageSize
	rows, err := s.db.QueryContext(ctx,
		`SELECT no, r, t, n, ts, id, p, txt
		 FROM thread
		 WHERE r = ? AND del >= 0
		 ORDER BY no ASC
		 LIMIT ? OFFSET ?`,
		tid, pageSize+1, offset,
	)
	if err != nil {
		return nil, false, fmt.Errorf("query replies: %w", err)
	}
	defer rows.Close()

	replies := make([]*ThreadDTO, 0, pageSize)
	for rows.Next() {
		var dto ThreadDTO
		if err := rows.Scan(
			&dto.No, &dto.ParentNo, &dto.Title, &dto.Name,
			&dto.CreatedAt, &dto.AuthorID, &dto.Image, &dto.Content,
		); err != nil {
			return nil, false, fmt.Errorf("scan reply: %w", err)
		}
		replies = append(replies, &dto)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("iterate replies: %w", err)
	}

	hasMore := false
	if len(replies) > pageSize {
		hasMore = true
		replies = replies[:pageSize]
	}
	thread.Replies = replies

	return thread, hasMore, nil
}

func (s *Server) createThread(
	ctx context.Context,
	bid uint64,
	req CreateThreadRequest,
	userID, country, ip string,
) (*ThreadDTO, error) {
	if s.db == nil {
		return nil, ErrDBUnavailable
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx,
		`INSERT INTO thread (t, n, id, p, txt, r, del, c, ip)
		 VALUES (?, ?, ?, ?, ?, 0, 0, ?, ?)`,
		req.Title, req.Name, userID, req.Image, req.Content, country, ip,
	)
	if err != nil {
		return nil, fmt.Errorf("insert thread: %w", err)
	}

	lastID, err := res.LastInsertId()
	if err != nil {
		return nil, fmt.Errorf("get last insert id: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT IGNORE INTO board (bid, tid) VALUES (?, ?)`,
		bid, lastID,
	); err != nil {
		return nil, fmt.Errorf("link thread to board: %w", err)
	}

	var createdAt string
	_ = tx.QueryRowContext(ctx, `SELECT ts FROM thread WHERE no = ?`, lastID).Scan(&createdAt)

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit tx: %w", err)
	}

	return &ThreadDTO{
		No:        uint64(lastID),
		Title:     req.Title,
		Name:      req.Name,
		AuthorID:  userID,
		Image:     req.Image,
		Content:   req.Content,
		CreatedAt: createdAt,
	}, nil
}

func (s *Server) createReply(
	ctx context.Context,
	parentTID uint64,
	req CreateThreadRequest,
	userID, country, ip string,
) (*ThreadDTO, error) {
	if s.db == nil {
		return nil, ErrDBUnavailable
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	var parentR uint64
	var parentDel int8
	err = tx.QueryRowContext(ctx,
		`SELECT r, del FROM thread WHERE no = ?`,
		parentTID,
	).Scan(&parentR, &parentDel)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("check parent thread: %w", err)
	}
	if parentDel < 0 {
		return nil, ErrNotFound
	}
	if parentR != 0 {
		return nil, ErrInvalidParent
	}

	res, err := tx.ExecContext(ctx,
		`INSERT INTO thread (t, n, id, p, txt, r, del, c, ip)
		 VALUES (?, ?, ?, ?, ?, ?, 0, ?, ?)`,
		req.Title, req.Name, userID, req.Image, req.Content, parentTID, country, ip,
	)
	if err != nil {
		return nil, fmt.Errorf("insert reply: %w", err)
	}

	lastID, err := res.LastInsertId()
	if err != nil {
		return nil, fmt.Errorf("get reply id: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE board
		 SET replynum = (SELECT COUNT(*) FROM thread WHERE r = ? AND del >= 0),
		     last = CURRENT_TIMESTAMP()
		 WHERE tid = ?`,
		parentTID, parentTID,
	); err != nil {
		return nil, fmt.Errorf("update board replynum: %w", err)
	}

	var createdAt string
	_ = tx.QueryRowContext(ctx, `SELECT ts FROM thread WHERE no = ?`, lastID).Scan(&createdAt)

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit reply tx: %w", err)
	}

	return &ThreadDTO{
		No:        uint64(lastID),
		ParentNo:  parentTID,
		Title:     req.Title,
		Name:      req.Name,
		AuthorID:  userID,
		Image:     req.Image,
		Content:   req.Content,
		CreatedAt: createdAt,
	}, nil
}

// softDeleteThread authorizes strictly by authenticated userID (never by spoofable IP).
func (s *Server) softDeleteThread(ctx context.Context, tid uint64, userID string) error {
	if s.db == nil {
		return ErrDBUnavailable
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	var ownerID string
	var parentNo uint64
	var del int8
	err = tx.QueryRowContext(ctx,
		`SELECT id, r, del FROM thread WHERE no = ? FOR UPDATE`,
		tid,
	).Scan(&ownerID, &parentNo, &del)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("lock thread: %w", err)
	}
	if del < 0 {
		return ErrNotFound
	}
	if ownerID != userID {
		return ErrForbidden
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE thread SET del = -1 WHERE no = ?`,
		tid,
	); err != nil {
		return fmt.Errorf("soft delete thread: %w", err)
	}

	if parentNo != 0 {
		if _, err := tx.ExecContext(ctx,
			`UPDATE board
			 SET replynum = (SELECT COUNT(*) FROM thread WHERE r = ? AND del >= 0)
			 WHERE tid = ?`,
			parentNo, parentNo,
		); err != nil {
			return fmt.Errorf("sync parent replynum: %w", err)
		}
	}

	return tx.Commit()
}

func (s *Server) threadExists(ctx context.Context, tid uint64) (bool, error) {
	if s.db == nil {
		return false, ErrDBUnavailable
	}
	var dummy int
	err := s.db.QueryRowContext(ctx,
		`SELECT 1 FROM thread WHERE no = ? AND del >= 0`,
		tid,
	).Scan(&dummy)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (s *Server) getReactions(ctx context.Context, tid uint64) ([]ReactionItem, error) {
	exists, err := s.threadExists(ctx, tid)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, ErrNotFound
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT reaction, count
		 FROM reactions_alt
		 WHERE tid = ?
		 ORDER BY count DESC, timestamp ASC`,
		tid,
	)
	if err != nil {
		return nil, fmt.Errorf("query reactions: %w", err)
	}
	defer rows.Close()

	items := make([]ReactionItem, 0)
	for rows.Next() {
		var item ReactionItem
		if err := rows.Scan(&item.Emoji, &item.Count); err != nil {
			return nil, fmt.Errorf("scan reaction: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate reactions: %w", err)
	}

	return items, nil
}

func (s *Server) addReaction(ctx context.Context, tid uint64, emoji string) error {
	exists, err := s.threadExists(ctx, tid)
	if err != nil {
		return err
	}
	if !exists {
		return ErrNotFound
	}

	_, err = s.db.ExecContext(ctx,
		`INSERT INTO reactions_alt (tid, reaction, count)
		 VALUES (?, ?, 1)
		 ON DUPLICATE KEY UPDATE count = count + 1, timestamp = CURRENT_TIMESTAMP`,
		tid, []byte(emoji),
	)
	if err != nil {
		return fmt.Errorf("upsert reaction: %w", err)
	}
	return nil
}

// getThreadsByIDs batch-loads threads in the exact order of tids, safely skipping
// deleted or missing threads without panicking.
func (s *Server) getThreadsByIDs(ctx context.Context, tids []uint64, previewReplies int) ([]*ThreadDTO, error) {
	if s.db == nil {
		return nil, ErrDBUnavailable
	}
	if len(tids) == 0 {
		return []*ThreadDTO{}, nil
	}

	placeholders := make([]string, len(tids))
	args := make([]any, len(tids))
	for i, tid := range tids {
		placeholders[i] = "?"
		args[i] = tid
	}

	query := fmt.Sprintf(
		`SELECT t.no, t.r, t.t, t.n, t.ts, t.id, t.p, t.txt, COALESCE(b.replynum, 0)
		 FROM thread AS t
		 LEFT JOIN board AS b ON b.tid = t.no
		 WHERE t.no IN (%s) AND t.del >= 0`,
		strings.Join(placeholders, ","),
	)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("batch query threads: %w", err)
	}
	defer rows.Close()

	byID := make(map[uint64]*ThreadDTO, len(tids))
	for rows.Next() {
		var dto ThreadDTO
		if err := rows.Scan(
			&dto.No, &dto.ParentNo, &dto.Title, &dto.Name,
			&dto.CreatedAt, &dto.AuthorID, &dto.Image, &dto.Content, &dto.ReplyCount,
		); err != nil {
			return nil, fmt.Errorf("scan batch thread: %w", err)
		}
		if dto.ReplyCount < 0 {
			dto.ReplyCount = 0
		}
		byID[dto.No] = &dto
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate batch threads: %w", err)
	}

	ordered := make([]*ThreadDTO, 0, len(byID))
	foundTopLevel := make([]uint64, 0, len(byID))
	for _, tid := range tids {
		if th, ok := byID[tid]; ok {
			ordered = append(ordered, th)
			if th.ParentNo == 0 {
				foundTopLevel = append(foundTopLevel, th.No)
			}
		}
	}

	if previewReplies > 0 && len(foundTopLevel) > 0 {
		previews, err := s.batchPreviewReplies(ctx, foundTopLevel, previewReplies)
		if err != nil {
			return nil, err
		}
		for _, th := range ordered {
			if th.ParentNo == 0 {
				th.Replies = previews[th.No]
			}
		}
	}

	return ordered, nil
}

func (s *Server) ensureRandomPoolTable() error {
	if s.coverDB == nil {
		return ErrDBUnavailable
	}
	_, err := s.coverDB.Exec(`
		CREATE TABLE IF NOT EXISTS random_pools (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			pool TEXT NOT NULL,
			url TEXT NOT NULL,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		);
		CREATE INDEX IF NOT EXISTS idx_random_pools_pool ON random_pools(pool);
	`)
	return err
}

func (s *Server) searchThreads(ctx context.Context, keyword string, bid uint64, limit int) ([]*ThreadDTO, error) {
	if s.db == nil {
		return nil, ErrDBUnavailable
	}
	like := "%" + keyword + "%"
	var (
		rows *sql.Rows
		err  error
	)
	if bid > 0 {
		rows, err = s.db.QueryContext(ctx,
			`SELECT t.no, t.r, t.t, t.n, t.ts, t.id, t.p, t.txt, COALESCE(b.replynum, 0)
			 FROM board AS b
			 INNER JOIN thread AS t ON b.tid = t.no
			 WHERE b.bid = ? AND t.del >= 0 AND (t.t LIKE ? OR t.txt LIKE ?)
			 ORDER BY t.no DESC
			 LIMIT ?`,
			bid, like, like, limit,
		)
	} else {
		rows, err = s.db.QueryContext(ctx,
			`SELECT t.no, t.r, t.t, t.n, t.ts, t.id, t.p, t.txt, COALESCE(b.replynum, 0)
			 FROM thread AS t
			 LEFT JOIN board AS b ON b.tid = t.no
			 WHERE t.del >= 0 AND (t.t LIKE ? OR t.txt LIKE ?)
			 ORDER BY t.no DESC
			 LIMIT ?`,
			like, like, limit,
		)
	}
	if err != nil {
		return nil, fmt.Errorf("search threads: %w", err)
	}
	defer rows.Close()

	out := make([]*ThreadDTO, 0, limit)
	for rows.Next() {
		var dto ThreadDTO
		if err := rows.Scan(
			&dto.No, &dto.ParentNo, &dto.Title, &dto.Name,
			&dto.CreatedAt, &dto.AuthorID, &dto.Image, &dto.Content, &dto.ReplyCount,
		); err != nil {
			return nil, fmt.Errorf("scan search thread: %w", err)
		}
		if dto.ReplyCount < 0 {
			dto.ReplyCount = 0
		}
		out = append(out, &dto)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate search threads: %w", err)
	}
	return out, nil
}
