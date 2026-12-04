package store

import (
	"database/sql"
	"time"

	_ "modernc.org/sqlite"
)

// Meal — один приём пищи.
type Meal struct {
	ID        int64
	UserID    int64
	Date      string // YYYY-MM-DD
	CreatedAt time.Time
	Dish      string
	Grams     int
	Calories  float64
	Protein   float64
	Fat       float64
	Carbs     float64
}

// UserSettings — настройки пользователя.
type UserSettings struct {
	UserID    int64
	APIKey    string
	Model     string
	GoalCal   float64
	GoalP     float64
	GoalF     float64
	GoalC     float64
	Weight    float64
	Height    float64
	Age       int
	Gender    string // "м" или "ж"
	Activity  float64
	Place     string // дом / столовая / ресторан / ...
}

type Store struct {
	db *sql.DB
}

func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) migrate() error {
	_, err := s.db.Exec(`
	CREATE TABLE IF NOT EXISTS users (
		user_id INTEGER PRIMARY KEY,
		api_key TEXT DEFAULT '',
		model TEXT DEFAULT '',
		goal_cal REAL DEFAULT 0,
		goal_p REAL DEFAULT 0,
		goal_f REAL DEFAULT 0,
		goal_c REAL DEFAULT 0,
		weight REAL DEFAULT 0,
		height REAL DEFAULT 0,
		age INTEGER DEFAULT 0,
		gender TEXT DEFAULT '',
		activity REAL DEFAULT 1.375
	);
	CREATE TABLE IF NOT EXISTS meals (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		user_id INTEGER NOT NULL,
		date TEXT NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		dish TEXT NOT NULL,
		grams INTEGER DEFAULT 0,
		calories REAL DEFAULT 0,
		protein REAL DEFAULT 0,
		fat REAL DEFAULT 0,
		carbs REAL DEFAULT 0
	);
	CREATE INDEX IF NOT EXISTS idx_meals_user_date ON meals(user_id, date);
	CREATE TABLE IF NOT EXISTS user_notes (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		user_id INTEGER NOT NULL,
		note TEXT NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);
	CREATE INDEX IF NOT EXISTS idx_notes_user ON user_notes(user_id);
	CREATE TABLE IF NOT EXISTS card_msgs (
		bot_msg_id INTEGER PRIMARY KEY,
		user_id INTEGER NOT NULL,
		meal_id INTEGER NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);
	`)
	if err != nil {
		return err
	}
	// place — дефолтное место приёма пищи (дом/столовая/ресторан)
	var hasPlace bool
	rows, err := s.db.Query(`PRAGMA table_info(users)`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt interface{}
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return err
		}
		if name == "place" {
			hasPlace = true
		}
	}
	rows.Close()
	if !hasPlace {
		if _, err := s.db.Exec(`ALTER TABLE users ADD COLUMN place TEXT DEFAULT ''`); err != nil {
			return err
		}
	}
	return nil
}

func Today() string { return time.Now().Format("2006-01-02") }

func (s *Store) AddMeal(m Meal) (int64, error) {
	res, err := s.db.Exec(
		`INSERT INTO meals (user_id, date, created_at, dish, grams, calories, protein, fat, carbs)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.UserID, m.Date, time.Now().Format(time.RFC3339),
		m.Dish, m.Grams, m.Calories, m.Protein, m.Fat, m.Carbs,
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) MealsByDate(userID int64, date string) ([]Meal, error) {
	rows, err := s.db.Query(
		`SELECT id, user_id, date, dish, grams, calories, protein, fat, carbs, created_at
		 FROM meals WHERE user_id=? AND date=? ORDER BY id`,
		userID, date,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Meal
	for rows.Next() {
		var m Meal
		var created string
		if err := rows.Scan(&m.ID, &m.UserID, &m.Date, &m.Dish, &m.Grams,
			&m.Calories, &m.Protein, &m.Fat, &m.Carbs, &created); err != nil {
			return nil, err
		}
		if t, err := time.Parse(time.RFC3339, created); err == nil {
			m.CreatedAt = t
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// DayTotals — суммарное КБЖУ за дату.
func (s *Store) DayTotals(userID int64, date string) (cal, p, f, c float64, count int, err error) {
	row := s.db.QueryRow(
		`SELECT COALESCE(SUM(calories),0), COALESCE(SUM(protein),0),
		        COALESCE(SUM(fat),0), COALESCE(SUM(carbs),0), COUNT(*)
		 FROM meals WHERE user_id=? AND date=?`, userID, date)
	err = row.Scan(&cal, &p, &f, &c, &count)
	return
}

// WeekTotals — итоги за последние n дней (включая date).
func (s *Store) WeekTotals(userID int64, endDate string, n int) ([]DaySum, error) {
	end, err := time.Parse("2006-01-02", endDate)
	if err != nil {
		return nil, err
	}
	var out []DaySum
	for i := n - 1; i >= 0; i-- {
		d := end.AddDate(0, 0, -i).Format("2006-01-02")
		cal, _, _, _, cnt, err := s.DayTotals(userID, d)
		if err != nil {
			return nil, err
		}
		out = append(out, DaySum{Date: d, Calories: cal, Count: cnt})
	}
	return out, nil
}

type DaySum struct {
	Date     string
	Calories float64
	Count    int
}

func (s *Store) DeleteLast(userID int64, date string) error {
	_, err := s.db.Exec(
		`DELETE FROM meals WHERE id = (SELECT id FROM meals WHERE user_id=? AND date=? ORDER BY id DESC LIMIT 1)`,
		userID, date,
	)
	return err
}

func (s *Store) DeleteMealByID(userID, mealID int64) error {
	_, err := s.db.Exec(`DELETE FROM meals WHERE user_id=? AND id=?`, userID, mealID)
	return err
}

func (s *Store) UpdateMeal(userID, mealID int64, dish string, grams int, cal, p, f, c float64) error {
	_, err := s.db.Exec(`UPDATE meals SET dish=?, grams=?, calories=?, protein=?, fat=?, carbs=?
		WHERE user_id=? AND id=?`, dish, grams, cal, p, f, c, userID, mealID)
	return err
}

func (s *Store) GetMeal(userID, mealID int64) (Meal, error) {
	var m Meal
	var created string
	err := s.db.QueryRow(
		`SELECT id, user_id, date, dish, grams, calories, protein, fat, carbs, created_at
		 FROM meals WHERE user_id=? AND id=?`, userID, mealID,
	).Scan(&m.ID, &m.UserID, &m.Date, &m.Dish, &m.Grams,
		&m.Calories, &m.Protein, &m.Fat, &m.Carbs, &created)
	if err != nil {
		return m, err
	}
	if t, err := time.Parse(time.RFC3339, created); err == nil {
		m.CreatedAt = t
	}
	return m, nil
}

func (s *Store) ClearDay(userID int64, date string) error {
	_, err := s.db.Exec(`DELETE FROM meals WHERE user_id=? AND date=?`, userID, date)
	return err
}

func (s *Store) GetUser(userID int64) (UserSettings, error) {
	var u UserSettings
	u.UserID = userID
	row := s.db.QueryRow(`SELECT api_key, model, goal_cal, goal_p, goal_f, goal_c,
		weight, height, age, gender, activity, COALESCE(place,'') FROM users WHERE user_id=?`, userID)
	err := row.Scan(&u.APIKey, &u.Model, &u.GoalCal, &u.GoalP, &u.GoalF, &u.GoalC,
		&u.Weight, &u.Height, &u.Age, &u.Gender, &u.Activity, &u.Place)
	if err == sql.ErrNoRows {
		// создаём запись
		_, err2 := s.db.Exec(`INSERT INTO users (user_id, activity) VALUES (?, 1.375)`, userID)
		if err2 != nil {
			return u, err2
		}
		u.Activity = 1.375
		return u, nil
	}
	return u, err
}

func (s *Store) SetAPIKey(userID int64, key string) error {
	_, _ = s.GetUser(userID)
	_, err := s.db.Exec(`UPDATE users SET api_key=? WHERE user_id=?`, key, userID)
	return err
}

func (s *Store) SetModel(userID int64, model string) error {
	_, _ = s.GetUser(userID)
	_, err := s.db.Exec(`UPDATE users SET model=? WHERE user_id=?`, model, userID)
	return err
}

func (s *Store) SetGoals(userID int64, cal, p, f, c float64) error {
	_, _ = s.GetUser(userID)
	_, err := s.db.Exec(`UPDATE users SET goal_cal=?, goal_p=?, goal_f=?, goal_c=? WHERE user_id=?`,
		cal, p, f, c, userID)
	return err
}

func (s *Store) SetProfile(userID int64, weight, height float64, age int, gender string, activity float64) error {
	_, _ = s.GetUser(userID)
	_, err := s.db.Exec(`UPDATE users SET weight=?, height=?, age=?, gender=?, activity=? WHERE user_id=?`,
		weight, height, age, gender, activity, userID)
	return err
}

func (s *Store) SetPlace(userID int64, place string) error {
	_, _ = s.GetUser(userID)
	_, err := s.db.Exec(`UPDATE users SET place=? WHERE user_id=?`, place, userID)
	return err
}

// AddNote сохраняет уточнение пользователя (память для будущих оценок).
func (s *Store) AddNote(userID int64, note string) error {
	if _, err := s.db.Exec(`INSERT INTO user_notes (user_id, note) VALUES (?, ?)`, userID, note); err != nil {
		return err
	}
	// держим не больше 30 свежих
	_, err := s.db.Exec(`DELETE FROM user_notes WHERE user_id=? AND id NOT IN
		(SELECT id FROM user_notes WHERE user_id=? ORDER BY id DESC LIMIT 30)`, userID, userID)
	return err
}

func (s *Store) GetNotes(userID int64) ([]string, error) {
	rows, err := s.db.Query(`SELECT note FROM user_notes WHERE user_id=? ORDER BY id DESC LIMIT 30`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (s *Store) ClearNotes(userID int64) error {
	_, err := s.db.Exec(`DELETE FROM user_notes WHERE user_id=?`, userID)
	return err
}

// SaveCard запоминает связь сообщение-карточка -> приём (переживает рестарт).
func (s *Store) SaveCard(botMsgID, userID, mealID int64) {
	_, _ = s.db.Exec(`INSERT OR REPLACE INTO card_msgs (bot_msg_id, user_id, meal_id, created_at)
		VALUES (?, ?, ?, ?)`, botMsgID, userID, mealID, time.Now().Format(time.RFC3339))
	_, _ = s.db.Exec(`DELETE FROM card_msgs WHERE bot_msg_id NOT IN
		(SELECT bot_msg_id FROM card_msgs ORDER BY bot_msg_id DESC LIMIT 500)`)
}

// MealByCard возвращает приём по ID сообщения-карточки.
func (s *Store) MealByCard(botMsgID int64) (userID, mealID int64, ok bool) {
	err := s.db.QueryRow(`SELECT user_id, meal_id FROM card_msgs WHERE bot_msg_id=?`, botMsgID).
		Scan(&userID, &mealID)
	return userID, mealID, err == nil
}
