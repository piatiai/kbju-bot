package ai

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"strings"
	"time"
)

// MealItem — один компонент блюда: как модель посчитала итог.
type MealItem struct {
	Name     string  `json:"name"`
	Grams    int     `json:"grams"`
	Calories float64 `json:"calories"`
	Protein  float64 `json:"protein"`
	Fat      float64 `json:"fat"`
	Carbs    float64 `json:"carbs"`
}

// MealResult — результат оценки еды нейросетью.
type MealResult struct {
	Dish     string     `json:"dish"`
	Grams    int        `json:"grams"`
	Calories float64    `json:"calories"`
	Protein  float64    `json:"protein"`
	Fat      float64    `json:"fat"`
	Carbs    float64    `json:"carbs"`
	Items    []MealItem `json:"items"`
}

// UnmarshalJSON терпим к дробям: модель иногда отдаёт "grams": 27.5.
func (m *MealItem) UnmarshalJSON(data []byte) error {
	var aux struct {
		Name     string  `json:"name"`
		Grams    float64 `json:"grams"`
		Calories float64 `json:"calories"`
		Protein  float64 `json:"protein"`
		Fat      float64 `json:"fat"`
		Carbs    float64 `json:"carbs"`
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	m.Name = aux.Name
	m.Grams = int(math.Round(aux.Grams))
	m.Calories = aux.Calories
	m.Protein = aux.Protein
	m.Fat = aux.Fat
	m.Carbs = aux.Carbs
	return nil
}

// UnmarshalJSON терпим к дробям: модель иногда отдаёт "grams": 27.5.
func (m *MealResult) UnmarshalJSON(data []byte) error {
	var aux struct {
		Dish     string     `json:"dish"`
		Grams    float64    `json:"grams"`
		Calories float64    `json:"calories"`
		Protein  float64    `json:"protein"`
		Fat      float64    `json:"fat"`
		Carbs    float64    `json:"carbs"`
		Items    []MealItem `json:"items"`
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	m.Dish = aux.Dish
	m.Grams = int(math.Round(aux.Grams))
	m.Calories = aux.Calories
	m.Protein = aux.Protein
	m.Fat = aux.Fat
	m.Carbs = aux.Carbs
	m.Items = aux.Items
	return nil
}

type Client struct {
	APIKey  string
	BaseURL string
	Model   string
	// SessionID — если задан, отправляется как x-opencode-session
	// (требуется для OpenCode Go: https://opencode.ai/inference/go/...).
	SessionID string
	HTTP      *http.Client
}

func NewClient(apiKey, baseURL, model string) *Client {
	baseURL = strings.TrimRight(baseURL, "/")
	if baseURL == "" {
		baseURL = "https://api.openai.com/v1"
	}
	if model == "" {
		model = "gpt-4o-mini"
	}
	return &Client{
		APIKey:  apiKey,
		BaseURL: baseURL,
		Model:   model,
		HTTP:    &http.Client{Timeout: 90 * time.Second},
	}
}

const systemPrompt = `Ты — калькулятор КБЖУ. Оцени еду по фото или описанию.
Верни СТРОГО JSON без markdown, без пояснений, без эмодзи, без мнений и советов:
{"dish": "название блюда", "grams": 250, "calories": 320, "protein": 15.5, "fat": 12.0, "carbs": 35.0,
 "items": [{"name": "курица", "grams": 150, "calories": 250, "protein": 35.0, "fat": 8.0, "carbs": 0.0}]}
Правила:
- grams — примерный вес порции. calories — ккал на порцию. protein/fat/carbs — граммы.
- Вес определяй через масштаб: стандартная тарелка 24-27 см, вилка ~20 см, ложка ~18 см, рука взрослого. Сравни еду с посудой и приборами в кадре. Глубокая тарелка/миска — больше вес, плоская — меньше.
- items — из чего сложен итог: каждый видимый компонент со своим весом и КБЖУ. Сумма items должна сходиться с итогом.
- Если несколько блюд на фото — суммируй как один приём, в dish перечисли через запятую.
- Не уверен — оцени примерно по типовым значениям. Нули только если компонента реально нет.
- Никакого текста вне JSON.`

type chatMessage struct {
	Role    string      `json:"role"`
	Content interface{} `json:"content"`
}

type chatReq struct {
	Model          string      `json:"model"`
	Messages       []chatMessage `json:"messages"`
	Temperature    float64     `json:"temperature"`
	MaxTokens      int         `json:"max_tokens"`
	ResponseFormat map[string]string `json:"response_format,omitempty"`
}

type chatResp struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func (c *Client) doRequest(messages []chatMessage) (MealResult, error) {
	var lastErr error
	var lastRaw string
	// Две попытки: reasoning-модели иногда отдают пустой content.
	for attempt := 0; attempt < 2; attempt++ {
		raw, err := c.chatRaw(messages, 8000)
		if err != nil {
			lastErr = err
			continue
		}
		if out, ok := tryParseMeal(raw); ok {
			return out, nil
		}
		lastErr = fmt.Errorf("AI вернул не-JSON: %s", truncate(stripCodeFences(strings.TrimSpace(raw)), 300))
		lastRaw = raw
		log.Printf("AI PARSE FAIL model=%s raw=%s", c.Model, truncate(raw, 500))
	}
	// Ремонтный запрос: просим модель вернуть тот же ответ чистым JSON.
	if lastRaw != "" {
		repair := []chatMessage{
			{Role: "system", Content: "Верни ТОЛЬКО JSON без пояснений, без markdown."},
			{Role: "user", Content: "Вот твой предыдущий ответ. Перепиши его как чистый JSON в том же формате, ничего не меняя по смыслу:\n" + lastRaw},
		}
		raw, err := c.chatRaw(repair, 8000)
		if err == nil {
			if out, ok := tryParseMeal(raw); ok {
				return out, nil
			}
			log.Printf("AI REPAIR FAIL model=%s raw=%s", c.Model, truncate(raw, 500))
		}
	}
	return MealResult{}, lastErr
}

func tryParseMeal(raw string) (MealResult, bool) {
	var out MealResult
	content := stripCodeFences(strings.TrimSpace(raw))
	if content == "" {
		return out, false
	}
	if err := json.Unmarshal([]byte(content), &out); err == nil {
		return out, out.Dish != ""
	}
	// пробуем вырезать JSON из текста
	start := strings.Index(content, "{")
	end := strings.LastIndex(content, "}")
	if start >= 0 && end > start {
		if err := json.Unmarshal([]byte(content[start:end+1]), &out); err == nil {
			return out, out.Dish != ""
		}
	}
	return out, false
}

func (c *Client) chatRaw(messages []chatMessage, maxTokens int) (string, error) {
	if c.APIKey == "" {
		return "", fmt.Errorf("нет API-ключа. Введи командой /api ТВОЙ_КЛЮЧ или задай OPENAI_API_KEY в .env")
	}
	reqBody := chatReq{
		Model:          c.Model,
		Messages:       messages,
		Temperature:    0,
		MaxTokens:      maxTokens,
		ResponseFormat: map[string]string{"type": "json_object"},
	}
	b, _ := json.Marshal(reqBody)
	req, _ := http.NewRequest("POST", c.BaseURL+"/chat/completions", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	req.Header.Set("User-Agent", "kbju-bot/1.0")
	if c.SessionID != "" {
		req.Header.Set("x-opencode-session", c.SessionID)
	}

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("ошибка сети к AI: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		log.Printf("AI ERROR model=%s status=%d body=%s", c.Model, resp.StatusCode, string(raw))
		return "", fmt.Errorf("AI вернул %d: %s", resp.StatusCode, truncate(string(raw), 300))
	}
	var cr chatResp
	if err := json.Unmarshal(raw, &cr); err != nil {
		return "", fmt.Errorf("не смог разобрать ответ AI: %w", err)
	}
	if cr.Error != nil {
		return "", fmt.Errorf("ошибка AI: %s", cr.Error.Message)
	}
	if len(cr.Choices) == 0 {
		return "", fmt.Errorf("пустой ответ AI")
	}
	return strings.TrimSpace(cr.Choices[0].Message.Content), nil
}

// AnalyzePhoto оценивает фото еды. caption — подпись пользователя (может уточнять состав).
func (c *Client) AnalyzePhoto(jpegBytes []byte, caption string) (MealResult, error) {
	b64 := base64.StdEncoding.EncodeToString(jpegBytes)
	userText := "Оцени КБЖУ этого фото."
	if caption != "" {
		userText += " Уточнение от пользователя: " + caption
	}
	messages := []chatMessage{
		{Role: "system", Content: systemPrompt},
		{Role: "user", Content: []interface{}{
			map[string]interface{}{"type": "text", "text": userText},
			map[string]interface{}{
				"type": "image_url",
				"image_url": map[string]string{
					"url": "data:image/jpeg;base64," + b64,
				},
			},
		}},
	}
	return c.doRequest(messages)
}

// AnalyzeText оценивает текстовое описание ("съел 2 яйца и кусок хлеба").
func (c *Client) AnalyzeText(text string) (MealResult, error) {
	messages := []chatMessage{
		{Role: "system", Content: systemPrompt},
		{Role: "user", Content: "Оцени КБЖУ. Пользователь съел: " + text},
	}
	return c.doRequest(messages)
}

// Recalc пересчитывает уже записанный приём с учётом уточнения пользователя
// ("там было 3 яйца, а не 2", "без хлеба").
func (c *Client) Recalc(original MealResult, correction string) (MealResult, error) {
	origJSON, _ := json.Marshal(original)
	messages := []chatMessage{
		{Role: "system", Content: systemPrompt},
		{Role: "user", Content: "Исходная оценка приёма (JSON): " + string(origJSON) +
			"\nУточнение пользователя: " + correction +
			"\nПересчитай КБЖУ с учётом уточнения и верни полный JSON в том же формате."},
	}
	return c.doRequest(messages)
}

func stripCodeFences(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "```json")
	s = strings.TrimPrefix(s, "```")
	s = strings.TrimSuffix(s, "```")
	return strings.TrimSpace(s)
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
