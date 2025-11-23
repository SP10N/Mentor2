package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func handleTask(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 3 {
		respondError(w, http.StatusBadRequest, "Invalid task ID")
		return
	}

	taskID, err := strconv.Atoi(parts[2])
	if err != nil {
		respondError(w, http.StatusBadRequest, "Invalid task ID")
		return
	}

	userID := getUserID(r)

	if len(parts) == 3 && r.Method == http.MethodGet {
		var task TaskDetail
		err := db.QueryRow(`
            SELECT t.id, t.name, t.description, t.type, t.content, t.content_url, 
                   t.time_minutes, t.order_index, t.sprint_id, 
                   COALESCE(ut.completed, false), ut.completed_at
            FROM tasks t
            LEFT JOIN user_tasks ut ON t.id = ut.task_id AND ut.user_id = $1
            WHERE t.id = $2
        `, userID, taskID).Scan(&task.ID, &task.Name, &task.Description, &task.Type,
			&task.Content, &task.ContentURL, &task.TimeMinutes, &task.Order, &task.SprintID,
			&task.Completed, &task.CompletedAt)

		if err == sql.ErrNoRows {
			respondError(w, http.StatusNotFound, "Task not found")
			return
		}
		if err != nil {
			respondError(w, http.StatusInternalServerError, "Database error")
			return
		}

		task.TimeFormatted = fmt.Sprintf("%d мин", task.TimeMinutes)
		respondJSON(w, http.StatusOK, task)
		return
	}

	if len(parts) == 4 && r.Method == http.MethodPost {
		action := parts[3]
		completed := action == "complete"

		_, err := db.Exec(`
            INSERT INTO user_tasks (user_id, task_id, completed, completed_at)
            VALUES ($1, $2, $3, $4)
            ON CONFLICT (user_id, task_id) DO UPDATE SET
                completed = $3,
                completed_at = $4
        `, userID, taskID, completed, time.Now())

		if err != nil {
			respondError(w, http.StatusInternalServerError, "Database error")
			return
		}

		// ✅ НОВОЕ: Проверяем завершение спринта при отметке задачи
		if completed {
			go checkAndCompleteSprint(userID, taskID)
		}

		var task TaskDetail
		db.QueryRow(`
            SELECT t.id, t.name, t.description, t.type, t.content_url, t.time_minutes,
                   t.order_index, t.sprint_id, ut.completed, ut.completed_at
            FROM tasks t
            JOIN user_tasks ut ON t.id = ut.task_id
            WHERE t.id = $1 AND ut.user_id = $2
        `, taskID, userID).Scan(&task.ID, &task.Name, &task.Description, &task.Type,
			&task.ContentURL, &task.TimeMinutes, &task.Order, &task.SprintID,
			&task.Completed, &task.CompletedAt)

		task.TimeFormatted = fmt.Sprintf("%d мин", task.TimeMinutes)
		respondJSON(w, http.StatusOK, task)
		return
	}

	respondError(w, http.StatusNotFound, "Not found")
}

func handleTaskSolutions(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	taskID, _ := strconv.Atoi(parts[2])
	userID := getUserID(r)

	if r.Method == http.MethodGet {
		rows, _ := db.Query(`
            SELECT id, content, status, created_at, comment
            FROM task_solutions 
            WHERE task_id = $1 AND user_id = $2
            ORDER BY created_at DESC
        `, taskID, userID)
		defer rows.Close()

		solutions := []TaskSolution{}
		for rows.Next() {
			var s TaskSolution
			rows.Scan(&s.ID, &s.Content, &s.Status, &s.CreatedAt, &s.Comment)
			solutions = append(solutions, s)
		}
		respondJSON(w, http.StatusOK, map[string]interface{}{"solutions": solutions})
	} else if r.Method == http.MethodPost {
		var req struct {
			Content string `json:"content"`
		}
		json.NewDecoder(r.Body).Decode(&req)

		var id int
		db.QueryRow(`
            INSERT INTO task_solutions (task_id, user_id, content, status)
            VALUES ($1, $2, $3, 'pending') RETURNING id
        `, taskID, userID, req.Content).Scan(&id)

		respondJSON(w, http.StatusOK, map[string]interface{}{"id": id})
	}
}

// ✅ НОВАЯ ФУНКЦИЯ: Проверка завершения спринта
func checkAndCompleteSprint(userID, taskID int) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("Panic in checkAndCompleteSprint: %v", r)
		}
	}()

	// Получаем sprint_id задачи
	var sprintID int
	err := db.QueryRow(`SELECT sprint_id FROM tasks WHERE id = $1`, taskID).Scan(&sprintID)
	if err != nil {
		log.Printf("Failed to get sprint_id: %v", err)
		return
	}

	// Проверяем все ли задачи спринта выполнены
	var allCompleted bool
	err = db.QueryRow(`
        SELECT COUNT(*) = COUNT(CASE WHEN ut.completed THEN 1 END)
        FROM tasks t
        LEFT JOIN user_tasks ut ON t.id = ut.task_id AND ut.user_id = $1
        WHERE t.sprint_id = $2
    `, userID, sprintID).Scan(&allCompleted)

	if err != nil || !allCompleted {
		return
	}

	// ✅ Обновляем статус спринта на completed
	_, err = db.Exec(`
        UPDATE user_sprints 
        SET status = 'completed', completed_at = NOW()
        WHERE user_id = $1 AND sprint_id = $2
    `, userID, sprintID)

	if err != nil {
		log.Printf("Failed to update sprint status: %v", err)
		return
	}

	log.Printf("Sprint %d completed for user %d", sprintID, userID)

	// ✅ Отправляем уведомление в Telegram
	go sendSprintCompletionNotification(userID, sprintID)

	// ✅ Назначаем следующий спринт
	go assignNextSprint(userID, sprintID)
}

// ✅ НОВАЯ ФУНКЦИЯ: Отправка уведомления о завершении спринта
func sendSprintCompletionNotification(userID, sprintID int) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("Panic in sendSprintCompletionNotification: %v", r)
		}
	}()

	// Получаем telegram_id пользователя и название спринта
	var telegramID, sprintName, userName string
	err := db.QueryRow(`
        SELECT u.telegram_id, u.name, s.name
        FROM users u
        INNER JOIN sprints s ON s.id = $2
        WHERE u.id = $1
    `, userID, sprintID).Scan(&telegramID, &userName, &sprintName)

	if err != nil {
		log.Printf("Failed to get user/sprint data: %v", err)
		return
	}

	if telegramID == "" {
		log.Printf("User %d has no telegram_id", userID)
		return
	}

	// Получаем токен бота из env
	botToken := getEnv("TELEGRAM_BOT_TOKEN", "")
	if botToken == "" {
		log.Printf("TELEGRAM_BOT_TOKEN not set")
		return
	}

	// Формируем сообщение
	message := fmt.Sprintf(
		"🎉 *Поздравляем, %s!*\n\n"+
			"Вы успешно завершили спринт:\n"+
			"*%s*\n\n"+
			"Продолжайте в том же духе! 💪",
		userName, sprintName,
	)

	// Отправляем через Telegram Bot API
	err = sendTelegramMessage(botToken, telegramID, message)
	if err != nil {
		log.Printf("Failed to send Telegram notification: %v", err)
	} else {
		log.Printf("Sprint completion notification sent to user %d", userID)
	}
}

// ✅ НОВАЯ ФУНКЦИЯ: Назначение следующего спринта
func assignNextSprint(userID, completedSprintID int) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("Panic in assignNextSprint: %v", r)
		}
	}()

	// Находим следующий спринт по order_index
	var nextSprintID int
	var nextSprintName string
	err := db.QueryRow(`
        SELECT s.id, s.name
        FROM sprints s
        LEFT JOIN user_sprints us ON s.id = us.sprint_id AND us.user_id = $2
        WHERE s.order_index > (
            SELECT order_index FROM sprints WHERE id = $1
        )
        AND (us.sprint_id IS NULL OR us.status IN ('locked', 'completed'))
        ORDER BY s.order_index ASC
        LIMIT 1
    `, completedSprintID, userID).Scan(&nextSprintID, &nextSprintName)

	if err == sql.ErrNoRows {
		log.Printf("No more sprints to assign for user %d", userID)

		// Отправляем сообщение о завершении всех спринтов
		var telegramID string
		db.QueryRow(`SELECT telegram_id FROM users WHERE id = $1`, userID).Scan(&telegramID)

		botToken := getEnv("TELEGRAM_BOT_TOKEN", "")
		if botToken != "" && telegramID != "" {
			message := "🏆 *Невероятно!*\n\nВы завершили ВСЕ спринты! Поздравляем с успешным обучением! 🎓"
			sendTelegramMessage(botToken, telegramID, message)
		}
		return
	}

	if err != nil {
		log.Printf("Failed to find next sprint: %v", err)
		return
	}

	// Назначаем следующий спринт или обновляем статус на active
	_, err = db.Exec(`
        INSERT INTO user_sprints (user_id, sprint_id, status, started_at)
        VALUES ($1, $2, 'active', NOW())
        ON CONFLICT (user_id, sprint_id) DO UPDATE SET
            status = 'active',
            started_at = NOW()
    `, userID, nextSprintID)

	if err != nil {
		log.Printf("Failed to assign next sprint: %v", err)
		return
	}

	log.Printf("Next sprint %d assigned to user %d", nextSprintID, userID)

	// Отправляем уведомление о новом спринте
	var telegramID string
	db.QueryRow(`SELECT telegram_id FROM users WHERE id = $1`, userID).Scan(&telegramID)

	botToken := getEnv("TELEGRAM_BOT_TOKEN", "")
	if botToken != "" && telegramID != "" {
		message := fmt.Sprintf(
			"📚 *Новый спринт назначен!*\n\n"+
				"Вам доступен новый спринт:\n"+
				"*%s*\n\n"+
				"Откройте миниапп для начала работы.",
			nextSprintName,
		)
		sendTelegramMessage(botToken, telegramID, message)
	}
}

// ✅ НОВАЯ ФУНКЦИЯ: Отправка сообщения в Telegram
func sendTelegramMessage(botToken, chatID, text string) error {
	url := fmt.Sprintf("https://api.telegram.org/bot%s/sendMessage", botToken)

	payload := map[string]interface{}{
		"chat_id":    chatID,
		"text":       text,
		"parse_mode": "Markdown",
	}

	jsonData, _ := json.Marshal(payload)

	resp, err := http.Post(url, "application/json", bytes.NewBuffer(jsonData))
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("telegram API error: %s", body)
	}

	return nil
}

func UpdateUserTask(w http.ResponseWriter, r *http.Request) {
	// Получить userID
	userID := getUserID(r)

	// Получить taskID из URL
	parts := strings.Split(r.URL.Path, "/")
	taskID, err := strconv.Atoi(parts[len(parts)-1])
	if err != nil {
		respondError(w, http.StatusBadRequest, "Invalid task ID")
		return
	}

	// Парсинг тела запроса
	var body struct {
		Completed bool `json:"completed"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	// Обновить статус задачи
	var completedAt *time.Time
	if body.Completed {
		now := time.Now()
		completedAt = &now
	}

	_, err = db.Exec(`
        INSERT INTO user_tasks (user_id, task_id, completed, completed_at)
        VALUES ($1, $2, $3, $4)
        ON CONFLICT (user_id, task_id) 
        DO UPDATE SET completed = $3, completed_at = $4
    `, userID, taskID, body.Completed, completedAt)

	if err != nil {
		respondError(w, http.StatusInternalServerError, "Failed to update task")
		return
	}

	// ✅ Если задача выполнена, проверить завершение спринта
	if body.Completed {
		var sprintID int
		err = db.QueryRow(`
            SELECT sprint_id FROM tasks WHERE id = $1
        `, taskID).Scan(&sprintID)

		if err == nil {
			go checkAndCompleteSprint(userID, sprintID)
		}
	}

	respondJSON(w, http.StatusOK, map[string]interface{}{
		"completed": body.Completed,
	})
}
