# КБЖУ-бот (Telegram + Go + AI)

Присылаешь фото еды → бот оценивает КБЖУ через нейросеть, запоминает по дням, считает итоги, нормы и цели.

## 1. Создай бота
1. Напиши [@BotFather](https://t.me/BotFather) → `/newbot` → получи токен вида `123:ABC...`

## 2. Запуск (2 минуты)

```bash
cd kbju-bot
cp .env.example .env
# вставь TELEGRAM_TOKEN в .env
go mod tidy
go run .
```

Бот в Telegram уже работает. Дальше:

- либо пропиши `OPENAI_API_KEY` в `.env` один раз для всех,
- либо каждый пользователь вводит свой ключ прямо в боте: `/api ТВОЙ_КЛЮЧ`

Подходит **любой OpenAI-совместимый API**:
- OpenAI: `OPENAI_BASE_URL=https://api.openai.com/v1`, модель `gpt-4o-mini`
- OpenRouter: `OPENAI_BASE_URL=https://openrouter.ai/api/v1`, модель напр. `openai/gpt-4o-mini`

Сменить модель в боте: `/model gpt-4o`

## 3. Как пользоваться

| Что сделать | Как |
|---|---|
| Оценить еду | пришли **фото** (можно с подписью) или напиши `2 яйца и хлеб с сыром` |
| Итог дня | `/today` |
| Вчера | `/yesterday` |
| Любой день | `/day 2026-12-01` |
| Неделя | `/week` |
| Цель | `/goal 2200` или `/goal 2200 150 70 250` (ккал + БЖУ) |
| Норма по телу | `/norm 80 180 25 м` → посчитает BMR/TDEE, похудение/набор, поставит цель |
| Удалить последнее | `/del` или кнопка ↩️ под карточкой |
| Очистить день | `/reset` |
| Свой API-ключ | `/api sk-...` |
| Модель | `/model gpt-4o-mini` |

Всё хранится в `kbju.db` (SQLite) — по пользователям и датам.

## 4. На сервер (systemd)

```bash
go build -o kbju-bot .
sudo cp kbju-bot /usr/local/bin/
# .env рядом, затем systemd unit или docker
```

Docker:
```bash
docker build -t kbju-bot .
docker run -d --restart unless-stopped --env-file .env -v $(pwd)/kbju.db:/app/kbju.db kbju-bot
```
