package main

import (
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/joho/godotenv"

	"kbju-bot/internal/ai"
	"kbju-bot/internal/store"
)

// cardMeals связывает сообщение-карточку бота с приёмом пищи,
// чтобы уточнение ответом на карточку пересчитывало именно её.
// Дублируется в БД, чтобы переживать рестарты.
var (
	cardMeals   = map[int]int64{}
	cardMealsMu sync.Mutex
)

func trackCard(st *store.Store, botMsgID int, userID, mealID int64) {
	cardMealsMu.Lock()
	cardMeals[botMsgID] = mealID
	// чистим старые, чтобы не росло бесконечно
	if len(cardMeals) > 200 {
		for id := range cardMeals {
			delete(cardMeals, id)
			break
		}
	}
	cardMealsMu.Unlock()
	st.SaveCard(int64(botMsgID), userID, mealID)
}

func mealByCard(st *store.Store, botMsgID int) (int64, bool) {
	cardMealsMu.Lock()
	id, ok := cardMeals[botMsgID]
	cardMealsMu.Unlock()
	if ok {
		return id, true
	}
	_, mealID, ok := st.MealByCard(int64(botMsgID))
	return mealID, ok
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	_ = godotenv.Load()

	globalKey := env("OPENAI_API_KEY", "")
	baseURL := env("OPENAI_BASE_URL", "https://api.openai.com/v1")
	model := env("OPENAI_MODEL", "gpt-4o-mini")

	// Быстрая проверка без Telegram: go run . check [текст еды]
	if len(os.Args) > 1 && os.Args[1] == "check" {
		food := "яблоко 100 г"
		if len(os.Args) > 2 {
			food = strings.Join(os.Args[2:], " ")
		}
		c := ai.NewClient(globalKey, baseURL, model)
		if strings.Contains(baseURL, "opencode.ai") {
			c.SessionID = "kbju-check"
		}
		res, err := c.AnalyzeText(food)
		if err != nil {
			log.Fatalf("CHECK FAIL: %v", err)
		}
		fmt.Printf("CHECK OK: %s ~%dг %.0f ккал Б%.1f Ж%.1f У%.1f\n",
			res.Dish, res.Grams, res.Calories, res.Protein, res.Fat, res.Carbs)
		for _, it := range res.Items {
			fmt.Printf("  - %s %dг: %.0f ккал\n", it.Name, it.Grams, it.Calories)
		}
		return
	}

	token := env("TELEGRAM_TOKEN", "")
	if token == "" {
		log.Fatal("TELEGRAM_TOKEN пуст. Создай бота через @BotFather и положи токен в .env")
	}
	dbPath := env("DB_PATH", "kbju.db")

	st, err := store.Open(dbPath)
	if err != nil {
		log.Fatalf("БД: %v", err)
	}

	bot, err := tgbotapi.NewBotAPI(token)
	if err != nil {
		log.Fatalf("Telegram: %v", err)
	}
	log.Printf("Бот запущен: @%s", bot.Self.UserName)

	u := tgbotapi.NewUpdate(0)
	u.Timeout = 60
	updates := bot.GetUpdatesChan(u)

	for upd := range updates {
		// Кнопки
		if upd.CallbackQuery != nil {
			handleCallback(bot, st, globalKey, baseURL, model, upd.CallbackQuery)
			continue
		}
		if upd.Message == nil {
			continue
		}
		msg := upd.Message
		userID := msg.From.ID

		// Фото
		if len(msg.Photo) > 0 {
			log.Printf("IN user=%d kind=photo replyTo=%d", userID, replyID(msg))
			handlePhoto(bot, st, globalKey, baseURL, model, msg)
			continue
		}

		text := strings.TrimSpace(msg.Text)
		if text == "" {
			continue
		}
		if strings.HasPrefix(text, "/") {
			log.Printf("IN user=%d kind=cmd text=%.40q", userID, text)
			handleCommand(bot, st, globalKey, baseURL, model, msg)
			continue
		}
		log.Printf("IN user=%d kind=text replyTo=%d text=%.60q", userID, replyID(msg), text)
		// Ответ на любое сообщение = правка самого свежего (черновик, карточка, приём)
		if msg.ReplyToMessage != nil {
			if handleReply(bot, st, globalKey, baseURL, model, msg, userID, text) {
				continue
			}
		}
		// Обычный текст = описание еды
		handleFoodText(bot, st, globalKey, baseURL, model, msg, userID)
	}
}

// ---------- helpers ----------

func userClient(st *store.Store, globalKey, baseURL, defModel string, userID int64) (*ai.Client, store.UserSettings) {
	u, _ := st.GetUser(userID)
	key := u.APIKey
	if key == "" {
		key = globalKey
	}
	m := u.Model
	if m == "" {
		m = defModel
	}
	c := ai.NewClient(key, baseURL, m)
	if strings.Contains(baseURL, "opencode.ai") {
		c.SessionID = fmt.Sprintf("kbju-%d", userID)
	}
	return c, u
}

func send(bot *tgbotapi.BotAPI, chatID int64, text string) {
	m := tgbotapi.NewMessage(chatID, text)
	m.ParseMode = "HTML"
	_, _ = bot.Send(m)
}

func replyID(msg *tgbotapi.Message) int {
	if msg.ReplyToMessage != nil {
		return msg.ReplyToMessage.MessageID
	}
	return 0
}

func mealCard(m ai.MealResult, dayCal, goalCal float64) string {
	s := fmt.Sprintf("<b>%s</b> (~%d г)\n", escape(m.Dish), m.Grams)
	s += fmt.Sprintf("<b>%.0f ккал</b> | Б %.1f · Ж %.1f · У %.1f\n", m.Calories, m.Protein, m.Fat, m.Carbs)
	if len(m.Items) > 0 {
		s += "Расчёт:\n"
		for _, it := range m.Items {
			s += fmt.Sprintf("— %s %d г: %.0f ккал (Б%.1f/Ж%.1f/У%.1f)\n",
				escape(it.Name), it.Grams, it.Calories, it.Protein, it.Fat, it.Carbs)
		}
	}
	if goalCal > 0 {
		s += fmt.Sprintf("День: <b>%.0f / %.0f</b> ккал", dayCal+m.Calories, goalCal)
	}
	return s
}

func escape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return r.Replace(s)
}

// pending — неподтверждённая карточка: ничто не пишется в дневник,
// пока пользователь не нажмёт «Добавить» / «Сохранить».
type pending struct {
	Seq          int
	UserID       int64
	Res          ai.MealResult
	MealID       int64
	DayBase      float64
	PreviewMsgID int
}

var (
	pendByMsg = map[int]*pending{}
	pendBySeq = map[int]*pending{}
	pendMu    sync.Mutex
	pendSeq   int
)

func stagePending(userID int64, res ai.MealResult, mealID int64, dayBase float64) int {
	pendMu.Lock()
	defer pendMu.Unlock()
	pendSeq++
	p := &pending{Seq: pendSeq, UserID: userID, Res: res, MealID: mealID, DayBase: dayBase}
	pendBySeq[p.Seq] = p
	if len(pendBySeq) > 200 {
		for seq, old := range pendBySeq {
			delete(pendBySeq, seq)
			if old.PreviewMsgID != 0 {
				delete(pendByMsg, old.PreviewMsgID)
			}
			break
		}
	}
	return p.Seq
}

func setPendingMsg(seq, msgID int) {
	pendMu.Lock()
	defer pendMu.Unlock()
	if p, ok := pendBySeq[seq]; ok {
		p.PreviewMsgID = msgID
		pendByMsg[msgID] = p
	}
}

func takePending(userID int64, seq int) (*pending, bool) {
	pendMu.Lock()
	defer pendMu.Unlock()
	p, ok := pendBySeq[seq]
	if !ok || p.UserID != userID {
		return nil, false
	}
	delete(pendBySeq, seq)
	if p.PreviewMsgID != 0 {
		delete(pendByMsg, p.PreviewMsgID)
	}
	return p, true
}

func pendingByMsg(userID int64, msgID int) (*pending, bool) {
	pendMu.Lock()
	defer pendMu.Unlock()
	p, ok := pendByMsg[msgID]
	if !ok || p.UserID != userID {
		return nil, false
	}
	return p, true
}

// previewKb: кнопки черновика.
func previewKb(seq int, isNew bool) tgbotapi.InlineKeyboardMarkup {
	okLabel, okData := "Сохранить", "save"
	if isNew {
		okLabel, okData = "Добавить", "add"
	}
	return tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData(okLabel, fmt.Sprintf("%s:%d", okData, seq)),
			tgbotapi.NewInlineKeyboardButtonData("Отмена", fmt.Sprintf("drop:%d", seq)),
		),
	)
}

// sendPreviewCard показывает черновик: в дневник ничего не пишется.
func sendPreviewCard(bot *tgbotapi.BotAPI, st *store.Store, chatID, userID int64, res ai.MealResult, mealID int64, dayBase float64, prefix string) {
	uset, _ := st.GetUser(userID)
	seq := stagePending(userID, res, mealID, dayBase)
	text := prefix + mealCard(res, dayBase, uset.GoalCal)
	kb := previewKb(seq, mealID == 0)
	m := tgbotapi.NewMessage(chatID, text)
	m.ParseMode = "HTML"
	m.ReplyMarkup = kb
	sent, err := bot.Send(m)
	if err != nil {
		log.Printf("PREVIEW_FAIL user=%d err=%v", userID, err)
		takePending(userID, seq)
		return
	}
	log.Printf("PREVIEW user=%d msg=%d seq=%d dish=%.40q cal=%.0f", userID, sent.MessageID, seq, res.Dish, res.Calories)
	setPendingMsg(seq, sent.MessageID)
}

// handleReply: ответ — это правка строго по цитате:
// сначала черновик с этим сообщением, потом итоговая карточка,
// потом (если цитата непонятно на что) — единственный открытый черновик,
// иначе последний приём за сегодня.
// Возвращает true, если сообщение обработано.
func handleReply(bot *tgbotapi.BotAPI, st *store.Store, globalKey, baseURL, defModel string, msg *tgbotapi.Message, userID int64, text string) bool {
	replyID := msg.ReplyToMessage.MessageID
	// 1) цитата на черновик
	if p, ok := pendingByMsg(userID, replyID); ok {
		log.Printf("ROUTE user=%d reply -> recalcPreview draft(seq=%d)", userID, p.Seq)
		recalcPreview(bot, st, globalKey, baseURL, defModel, msg, userID, p, text)
		return true
	}
	// 2) цитата на итоговую карточку
	if mealID, ok := mealByCard(st, replyID); ok {
		if _, err := st.GetMeal(userID, mealID); err == nil {
			log.Printf("ROUTE user=%d reply -> fix meal=%d", userID, mealID)
			handleCorrection(bot, st, globalKey, baseURL, defModel, msg, userID, mealID, text)
			return true
		}
	}
	// 3) цитата непонятно на что, но черновик открыт один — правим его
	pendMu.Lock()
	var only *pending
	n := 0
	for _, p := range pendBySeq {
		if p.UserID == userID {
			only = p
			n++
		}
	}
	pendMu.Unlock()
	if n == 1 {
		log.Printf("ROUTE user=%d reply(unknown quote) -> recalcPreview single draft(seq=%d)", userID, only.Seq)
		recalcPreview(bot, st, globalKey, baseURL, defModel, msg, userID, only, text)
		return true
	}
	// 4) запасной вариант: последний приём за сегодня
	meals, err := st.MealsByDate(userID, store.Today())
	if err == nil && len(meals) > 0 {
		last := meals[len(meals)-1]
		log.Printf("ROUTE user=%d reply -> fix last meal=%d", userID, last.ID)
		handleCorrection(bot, st, globalKey, baseURL, defModel, msg, userID, last.ID, text)
		return true
	}
	log.Printf("ROUTE user=%d reply -> new food (nothing to fix)", userID)
	return false
}

// recalcPreview пересчитывает черновик и правит его сообщение.
func recalcPreview(bot *tgbotapi.BotAPI, st *store.Store, globalKey, baseURL, defModel string, msg *tgbotapi.Message, userID int64, p *pending, correction string) {
	client, _ := userClient(st, globalKey, baseURL, defModel, userID)
	if client.APIKey == "" {
		send(bot, msg.Chat.ID, "Нет API-ключа: <code>/api ТВОЙ_КЛЮЧ</code>")
		return
	}
	wait, _ := bot.Send(tgbotapi.NewMessage(msg.Chat.ID, "Пересчитываю…"))
	res, err := client.Recalc(p.Res, correction)
	_, _ = bot.Request(tgbotapi.NewDeleteMessage(msg.Chat.ID, wait.MessageID))
	if err != nil {
		send(bot, msg.Chat.ID, "Не вышло: "+err.Error())
		return
	}
	pendMu.Lock()
	cur, ok := pendBySeq[p.Seq]
	still := ok && cur == p
	if still {
		p.Res = res
	}
	pendMu.Unlock()
	if !still {
		return
	}
	uset, _ := st.GetUser(userID)
	text := mealCard(res, p.DayBase, uset.GoalCal)
	kb := previewKb(p.Seq, p.MealID == 0)
	edit := tgbotapi.NewEditMessageText(msg.Chat.ID, p.PreviewMsgID, text)
	edit.ParseMode = "HTML"
	edit.ReplyMarkup = &kb
	if _, err := bot.Send(edit); err != nil {
		log.Printf("RECALC_EDIT_FAIL user=%d err=%v", userID, err)
	}
}

// confirmPending: пользователь нажал «Добавить»/«Сохранить» — пишем и правим сообщение в итоговую карточку.
func confirmPending(bot *tgbotapi.BotAPI, st *store.Store, q *tgbotapi.CallbackQuery, userID int64, seq int, isNew bool) {
	p, ok := takePending(userID, seq)
	if !ok || (isNew == (p.MealID != 0)) {
		_, _ = bot.Request(tgbotapi.NewCallback(q.ID, "Карточка устарела"))
		return
	}
	_, _ = bot.Request(tgbotapi.NewCallback(q.ID, ""))
	chatID := q.Message.Chat.ID
	msgID := q.Message.MessageID
	if isNew {
		mealID, err := st.AddMeal(store.Meal{
			UserID: userID, Date: store.Today(),
			Dish: p.Res.Dish, Grams: p.Res.Grams,
			Calories: p.Res.Calories, Protein: p.Res.Protein, Fat: p.Res.Fat, Carbs: p.Res.Carbs,
		})
		if err != nil {
			send(bot, chatID, "Не сохранил: "+err.Error())
			return
		}
		p.MealID = mealID
	} else {
		if err := st.UpdateMeal(userID, p.MealID, p.Res.Dish, p.Res.Grams, p.Res.Calories, p.Res.Protein, p.Res.Fat, p.Res.Carbs); err != nil {
			send(bot, chatID, "Не сохранил: "+err.Error())
			return
		}
	}
	uset, _ := st.GetUser(userID)
	text := mealCard(p.Res, p.DayBase, uset.GoalCal)
	kb := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("Удалить", fmt.Sprintf("del:%d", p.MealID)),
			tgbotapi.NewInlineKeyboardButtonData("Сегодня", "today"),
		),
	)
	edit := tgbotapi.NewEditMessageText(chatID, msgID, text)
	edit.ParseMode = "HTML"
	edit.ReplyMarkup = &kb
	if _, err := bot.Send(edit); err != nil {
		sendMealCard(bot, st, chatID, userID, p.MealID, p.Res, "")
		return
	}
	trackCard(st, msgID, userID, p.MealID)
}

// sendMealCard отправляет итоговую карточку (запасной путь, если правка сообщения не удалась).
func sendMealCard(bot *tgbotapi.BotAPI, st *store.Store, chatID, userID, mealID int64, res ai.MealResult, prefix string) {
	uset, _ := st.GetUser(userID)
	dayCal, _, _, _, _, _ := st.DayTotals(userID, store.Today())
	dayBefore := dayCal - res.Calories // DayTotals уже включает этот приём
	text := prefix + mealCard(res, dayBefore, uset.GoalCal)
	kb := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("Удалить", fmt.Sprintf("del:%d", mealID)),
			tgbotapi.NewInlineKeyboardButtonData("Сегодня", "today"),
		),
	)
	m := tgbotapi.NewMessage(chatID, text)
	m.ParseMode = "HTML"
	m.ReplyMarkup = kb
	sent, err := bot.Send(m)
	if err == nil {
		trackCard(st, sent.MessageID, userID, mealID)
	}
}

// handleCorrection пересчитывает приём по уточнению пользователя.
func handleCorrection(bot *tgbotapi.BotAPI, st *store.Store, globalKey, baseURL, defModel string, msg *tgbotapi.Message, userID, mealID int64, correction string) {
	orig, err := st.GetMeal(userID, mealID)
	if err != nil {
		send(bot, msg.Chat.ID, "Приём не найден, возможно уже удалён.")
		return
	}
	client, _ := userClient(st, globalKey, baseURL, defModel, userID)
	if client.APIKey == "" {
		send(bot, msg.Chat.ID, "Нет API-ключа: <code>/api ТВОЙ_КЛЮЧ</code>")
		return
	}
	wait, _ := bot.Send(tgbotapi.NewMessage(msg.Chat.ID, "Пересчитываю…"))
	origRes := ai.MealResult{Dish: orig.Dish, Grams: orig.Grams, Calories: orig.Calories,
		Protein: orig.Protein, Fat: orig.Fat, Carbs: orig.Carbs}
	res, err := client.Recalc(origRes, correction)
	_, _ = bot.Request(tgbotapi.NewDeleteMessage(msg.Chat.ID, wait.MessageID))
	if err != nil {
		send(bot, msg.Chat.ID, "Не вышло: "+err.Error())
		return
	}
	dayCal, _, _, _, _, _ := st.DayTotals(userID, store.Today())
	sendPreviewCard(bot, st, msg.Chat.ID, userID, res, mealID, dayCal-orig.Calories, "Исправил (проверь):\n\n")
}

// ---------- photo ----------

func handlePhoto(bot *tgbotapi.BotAPI, st *store.Store, globalKey, baseURL, defModel string, msg *tgbotapi.Message) {
	userID := msg.From.ID
	client, _ := userClient(st, globalKey, baseURL, defModel, userID)
	if client.APIKey == "" {
		send(bot, msg.Chat.ID, "🔑 Сначала задай API-ключ:\n<code>/api ТВОЙ_КЛЮЧ</code>\n\nПодходит любой OpenAI-совместимый ключ (OpenAI, OpenRouter и т.п.).\nЛибо попроси владельца бота прописать OPENAI_API_KEY в .env.")
		return
	}

	// берём самое большое фото
	photo := msg.Photo[len(msg.Photo)-1]
	file, err := bot.GetFile(tgbotapi.FileConfig{FileID: photo.FileID})
	if err != nil {
		send(bot, msg.Chat.ID, "Не смог скачать фото: "+err.Error())
		return
	}
	url := file.Link(bot.Token)
	resp, err := http.Get(url)
	if err != nil {
		send(bot, msg.Chat.ID, "Не смог скачать фото: "+err.Error())
		return
	}
	defer resp.Body.Close()
	imgBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		send(bot, msg.Chat.ID, "Не смог прочитать фото: "+err.Error())
		return
	}

	wait, _ := bot.Send(tgbotapi.NewMessage(msg.Chat.ID, "🔍 Смотрю фото, считаю КБЖУ…"))

	res, err := client.AnalyzePhoto(imgBytes, msg.Caption)
	_, _ = bot.Request(tgbotapi.NewDeleteMessage(msg.Chat.ID, wait.MessageID))
	if err != nil {
		send(bot, msg.Chat.ID, "⚠️ "+err.Error())
		return
	}
	if res.Calories == 0 {
		send(bot, msg.Chat.ID, "Не понял, что на фото. Подпиши что это текстом — тогда посчитаю.")
		return
	}

	dayBase, _, _, _, _, _ := st.DayTotals(userID, store.Today())
	sendPreviewCard(bot, st, msg.Chat.ID, userID, res, 0, dayBase, "")
}

func handleFoodText(bot *tgbotapi.BotAPI, st *store.Store, globalKey, baseURL, defModel string, msg *tgbotapi.Message, userID int64) {
	client, _ := userClient(st, globalKey, baseURL, defModel, userID)
	if client.APIKey == "" {
		send(bot, msg.Chat.ID, "🔑 Сначала задай API-ключ: <code>/api ТВОЙ_КЛЮЧ</code>")
		return
	}
	wait, _ := bot.Send(tgbotapi.NewMessage(msg.Chat.ID, "🔍 Считаю КБЖУ…"))
	res, err := client.AnalyzeText(msg.Text)
	_, _ = bot.Request(tgbotapi.NewDeleteMessage(msg.Chat.ID, wait.MessageID))
	if err != nil {
		send(bot, msg.Chat.ID, "⚠️ "+err.Error())
		return
	}
	if res.Calories == 0 {
		send(bot, msg.Chat.ID, "Не понял, что это за еда. Если это уточнение к последнему приёму — ответь на его карточку или напиши <code>/fix текст</code>.")
		return
	}
	dayBase, _, _, _, _, _ := st.DayTotals(userID, store.Today())
	sendPreviewCard(bot, st, msg.Chat.ID, userID, res, 0, dayBase, "")
}

// ---------- commands ----------

func handleCommand(bot *tgbotapi.BotAPI, st *store.Store, globalKey, baseURL, defModel string, msg *tgbotapi.Message) {
	parts := strings.Fields(msg.Text)
	cmd := strings.ToLower(parts[0])
	// отрезаем @имябота
	if i := strings.Index(cmd, "@"); i > 0 {
		cmd = cmd[:i]
	}
	args := ""
	if len(parts) > 1 {
		args = strings.Join(parts[1:], " ")
	}
	chatID := msg.Chat.ID
	userID := msg.From.ID

	switch cmd {
	case "/start":
		send(bot, chatID, "👋 <b>КБЖУ-бот</b>\n\n"+
			"📸 Пришли <b>фото еды</b> — посчитаю КБЖУ и запишу в дневник.\n"+
			"✍️ Или напиши текстом: <i>«2 яйца, кусок хлеба и сыр»</i>.\n"+
			"Не так посчитал — ответь на любое сообщение текстом правки или командой <code>/fix текст</code>.\n"+
			"Ничего само не записывается — под каждой карточкой жми «Добавить».\n\n"+
			"Команды:\n"+
			"📊 <code>/today</code> — итог за сегодня\n"+
			"📅 <code>/yesterday</code> — итог за вчера\n"+
			"📈 <code>/week</code> — статистика 7 дней\n"+
			"📆 <code>/day 2026-12-01</code> — любой день\n"+
			"🎯 <code>/goal 2200</code> — цель калорий\n"+
			"⚖️ <code>/norm 80 180 25 м</code> — расчёт нормы\n"+
			"↩️ <code>/del</code> — удалить последний приём\n"+
			"🗑 <code>/reset</code> — очистить сегодня\n"+
			"🔑 <code>/api КЛЮЧ</code> — свой API-ключ\n"+
			"❓ <code>/help</code> — помощь")

	case "/help":
		send(bot, chatID, "📸 Фото еды или текст — посчитаю и запишу.\n"+
			"Не так — ответь на карточку или <code>/fix текст</code>.\n\n"+
			"<code>/today</code> — сегодня\n<code>/yesterday</code> — вчера\n<code>/day 2026-12-01</code> — день\n<code>/week</code> — неделя\n"+
			"<code>/goal 2200</code> — цель\n<code>/norm вес рост возраст пол</code> — норма\n"+
			"<code>/del</code> — удалить последнее\n<code>/reset</code> — очистить день\n"+
			"<code>/api</code> — ключ\n<code>/model</code> — модель")

	case "/api":
		if args == "" {
			send(bot, chatID, "Использование: <code>/api ТВОЙ_КЛЮЧ</code>\nКлюч хранится только для тебя и используется для запросов к AI.")
			return
		}
		key := strings.TrimSpace(strings.Fields(args)[0])
		if len(key) < 8 {
			send(bot, chatID, "Похоже, ключ слишком короткий. Проверь и попробуй ещё раз.")
			return
		}
		if err := st.SetAPIKey(userID, key); err != nil {
			send(bot, chatID, "Не сохранил: "+err.Error())
			return
		}
		// удаляем сообщение с ключом из чата для безопасности
		_, _ = bot.Request(tgbotapi.NewDeleteMessage(chatID, msg.MessageID))
		send(bot, chatID, "✅ API-ключ сохранён! Теперь присылай фото еды 📸")

	case "/model":
		if args == "" {
			_, u := userClient(st, globalKey, baseURL, defModel, userID)
			m := u.Model
			if m == "" {
				m = defModel
			}
			send(bot, chatID, fmt.Sprintf("Текущая модель: <code>%s</code>\nСменить: <code>/model gpt-4o-mini</code>", escape(m)))
			return
		}
		m := strings.Fields(args)[0]
		_ = st.SetModel(userID, m)
		send(bot, chatID, "✅ Модель: <code>"+escape(m)+"</code>")

	case "/today":
		sendDay(bot, st, chatID, userID, store.Today(), "сегодня")

	case "/yesterday":
		y := time.Now().AddDate(0, 0, -1).Format("2006-01-02")
		sendDay(bot, st, chatID, userID, y, "вчера")

	case "/week":
		sums, err := st.WeekTotals(userID, store.Today(), 7)
		if err != nil {
			send(bot, chatID, "Ошибка: "+err.Error())
			return
		}
		var sb strings.Builder
		sb.WriteString("📈 <b>Последние 7 дней</b>\n\n")
		var total float64
		var maxCal float64
		for _, d := range sums {
			if d.Calories > maxCal {
				maxCal = d.Calories
			}
			total += d.Calories
		}
		if maxCal == 0 {
			maxCal = 1
		}
		for _, d := range sums {
			bar := int(d.Calories / maxCal * 10)
			sb.WriteString(fmt.Sprintf("%s — <b>%.0f</b> ккал %s <i>(%d)</i>\n",
				d.Date[5:], d.Calories, strings.Repeat("█", bar), d.Count))
		}
		sb.WriteString(fmt.Sprintf("\nСреднее: <b>%.0f</b> ккал/день", total/7))
		send(bot, chatID, sb.String())

	case "/goal":
		if args == "" {
			u, _ := st.GetUser(userID)
			if u.GoalCal == 0 {
				send(bot, chatID, "Цель не задана. Пример: <code>/goal 2200</code>\nМожно с БЖУ: <code>/goal 2200 150 70 250</code>")
			} else {
				send(bot, chatID, fmt.Sprintf("🎯 Твоя цель: <b>%.0f</b> ккал (Б %.0f / Ж %.0f / У %.0f)",
					u.GoalCal, u.GoalP, u.GoalF, u.GoalC))
			}
			return
		}
		f := strings.Fields(args)
		nums := []float64{}
		for _, x := range f {
			n, err := strconv.ParseFloat(strings.ReplaceAll(x, ",", "."), 64)
			if err == nil {
				nums = append(nums, n)
			}
		}
		if len(nums) < 1 {
			send(bot, chatID, "Пример: <code>/goal 2200</code> или <code>/goal 2200 150 70 250</code>")
			return
		}
		cal := nums[0]
		var p, fa, c float64
		if len(nums) >= 4 {
			p, fa, c = nums[1], nums[2], nums[3]
		} else {
			// авторазбивка по умолчанию: 25% Б / 30% Ж / 45% У
			p = cal * 0.25 / 4
			fa = cal * 0.30 / 9
			c = cal * 0.45 / 4
		}
		_ = st.SetGoals(userID, cal, p, fa, c)
		send(bot, chatID, fmt.Sprintf("✅ Цель сохранена: <b>%.0f</b> ккал\n🥩 Б %.0f г · 🧈 Ж %.0f г · 🍞 У %.0f г",
			cal, p, fa, c))

	case "/norm":
		// /norm 80 180 25 м [активность 1.2-1.9]
		f := strings.Fields(args)
		if len(f) < 4 {
			send(bot, chatID, "Использование: <code>/norm вес рост возраст пол</code>\nПример: <code>/norm 80 180 25 м</code>\nПол: <code>м</code> или <code>ж</code>. Активность можно 5-м числом: <code>/norm 80 180 25 м 1.55</code>")
			return
		}
		w, e1 := strconv.ParseFloat(strings.ReplaceAll(f[0], ",", "."), 64)
		h, e2 := strconv.ParseFloat(strings.ReplaceAll(f[1], ",", "."), 64)
		age, e3 := strconv.Atoi(f[2])
		gender := strings.ToLower(f[3])
		act := 1.375
		if len(f) >= 5 {
			if a, err := strconv.ParseFloat(strings.ReplaceAll(f[4], ",", "."), 64); err == nil && a >= 1.0 && a <= 2.0 {
				act = a
			}
		}
		if e1 != nil || e2 != nil || e3 != nil || (gender != "м" && gender != "ж" && gender != "m" && gender != "f") {
			send(bot, chatID, "Не понял данные. Пример: <code>/norm 80 180 25 м</code>")
			return
		}
		if gender == "m" {
			gender = "м"
		}
		if gender == "f" {
			gender = "ж"
		}
		var bmr float64
		if gender == "м" {
			bmr = 10*w + 6.25*h - 5*float64(age) + 5
		} else {
			bmr = 10*w + 6.25*h - 5*float64(age) - 161
		}
		tdee := bmr * act
		lose := tdee * 0.85
		gain := tdee * 1.15
		_ = st.SetProfile(userID, w, h, age, gender, act)
		_ = st.SetGoals(userID, tdee,
			tdee*0.25/4, tdee*0.30/9, tdee*0.45/4)
		send(bot, chatID, fmt.Sprintf(
			"⚖️ <b>Твоя норма</b>\n\nBMR: %.0f ккал\nTDEE (x%.2f): <b>%.0f</b> ккал\n"+
				"📉 Похудение (~-15%%): %.0f ккал\n📈 Набор (~+15%%): %.0f ккал\n\n"+
				"✅ Поставил тебе цель — поддержание %.0f ккал. Поменять: <code>/goal 2200</code>",
			bmr, act, tdee, lose, gain, tdee))

	case "/fix":
		if args == "" {
			send(bot, chatID, "Использование: ответь на карточку приёма уточнением\nили <code>/fix там было 3 яйца, а не 2</code> — исправит последний приём за сегодня.")
			return
		}
		meals, err := st.MealsByDate(userID, store.Today())
		if err != nil || len(meals) == 0 {
			send(bot, chatID, "Сегодня пока пусто, исправлять нечего.")
			return
		}
		last := meals[len(meals)-1]
		fakeMsg := *msg
		handleCorrection(bot, st, globalKey, baseURL, defModel, &fakeMsg, userID, last.ID, args)

	case "/del":
		if err := st.DeleteLast(userID, store.Today()); err != nil {
			send(bot, chatID, "Ошибка: "+err.Error())
			return
		}
		send(bot, chatID, "↩️ Последний приём за сегодня удалён.")

	case "/reset":
		kb := tgbotapi.NewInlineKeyboardMarkup(
			tgbotapi.NewInlineKeyboardRow(
				tgbotapi.NewInlineKeyboardButtonData("✅ Да, очистить", "reset_yes"),
				tgbotapi.NewInlineKeyboardButtonData("❌ Отмена", "reset_no"),
			),
		)
		m := tgbotapi.NewMessage(chatID, "Точно очистить всё за сегодня?")
		m.ReplyMarkup = kb
		_, _ = bot.Send(m)

	case "/day":
		// /day 2026-12-01 — показать любой день
		date := store.Today()
		label := "сегодня"
		if args != "" {
			d := strings.Fields(args)[0]
			if _, err := time.Parse("2006-01-02", d); err != nil {
				send(bot, chatID, "Формат: <code>/day 2026-12-01</code>")
				return
			}
			date = d
			label = d
		}
		sendDay(bot, st, chatID, userID, date, label)

	default:
		// неизвестная команда — пробуем как текст еды без слэша? нет, подсказка
		send(bot, chatID, "Не знаю такую команду. Пришли фото еды или нажми /help")
	}
}

func sendDay(bot *tgbotapi.BotAPI, st *store.Store, chatID, userID int64, date, label string) {
	meals, err := st.MealsByDate(userID, date)
	if err != nil {
		send(bot, chatID, "Ошибка: "+err.Error())
		return
	}
	if len(meals) == 0 {
		send(bot, chatID, fmt.Sprintf("📊 За %s пока пусто. Пришли фото еды 📸", label))
		return
	}
	u, _ := st.GetUser(userID)
	var cal, p, f, c float64
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("📊 <b>Итог за %s</b> (%s)\n\n", label, date))
	for i, m := range meals {
		sb.WriteString(fmt.Sprintf("%d. %s — <b>%.0f</b> ккал <i>(Б %.0f/Ж %.0f/У %.0f)</i>\n",
			i+1, escape(m.Dish), m.Calories, m.Protein, m.Fat, m.Carbs))
		cal += m.Calories
		p += m.Protein
		f += m.Fat
		c += m.Carbs
	}
	sb.WriteString(fmt.Sprintf("\n<b>Всего: %.0f ккал</b> | Б %.1f · Ж %.1f · У %.1f", cal, p, f, c))
	if u.GoalCal > 0 {
		left := u.GoalCal - cal
		status := fmt.Sprintf("Осталось: %.0f ккал", left)
		if left < 0 {
			status = fmt.Sprintf("Перебор: +%.0f ккал 😅", -left)
		}
		sb.WriteString(fmt.Sprintf("\n🎯 Цель %.0f ккал. %s", u.GoalCal, status))
	}
	send(bot, chatID, sb.String())
}

func handleCallback(bot *tgbotapi.BotAPI, st *store.Store, globalKey, baseURL, defModel string, q *tgbotapi.CallbackQuery) {
	_, _ = bot.Request(tgbotapi.NewCallback(q.ID, ""))
	data := q.Data
	chatID := q.Message.Chat.ID
	userID := q.From.ID

	switch {
	case data == "today":
		sendDay(bot, st, chatID, userID, store.Today(), "сегодня")
	case strings.HasPrefix(data, "add:"):
		seq, _ := strconv.Atoi(strings.TrimPrefix(data, "add:"))
		confirmPending(bot, st, q, userID, seq, true)
	case strings.HasPrefix(data, "save:"):
		seq, _ := strconv.Atoi(strings.TrimPrefix(data, "save:"))
		confirmPending(bot, st, q, userID, seq, false)
	case strings.HasPrefix(data, "drop:"):
		seq, _ := strconv.Atoi(strings.TrimPrefix(data, "drop:"))
		if _, ok := takePending(userID, seq); !ok {
			_, _ = bot.Request(tgbotapi.NewCallback(q.ID, "Карточка устарела"))
			break
		}
		_, _ = bot.Request(tgbotapi.NewDeleteMessage(chatID, q.Message.MessageID))
	case data == "reset_yes":
		_ = st.ClearDay(userID, store.Today())
		_, _ = bot.Request(tgbotapi.NewDeleteMessage(chatID, q.Message.MessageID))
		send(bot, chatID, "🗑 День очищен.")
	case data == "reset_no":
		_, _ = bot.Request(tgbotapi.NewDeleteMessage(chatID, q.Message.MessageID))
	case strings.HasPrefix(data, "del:"):
		id, _ := strconv.ParseInt(strings.TrimPrefix(data, "del:"), 10, 64)
		_ = st.DeleteMealByID(userID, id)
		_, _ = bot.Request(tgbotapi.NewDeleteMessage(chatID, q.Message.MessageID))
		send(bot, chatID, "Приём удалён.")
	}
}
