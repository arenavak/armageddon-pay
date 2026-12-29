# Armageddon Pay

One payment service for many projects. A project asks for a payment through the API, the customer pays, and the project gets a signed callback. You manage everything in a web panel and in a Telegram bot.

| Method | How it is confirmed |
|---|---|
| Card to card | the customer sends a receipt, you approve it in the panel or in Telegram |
| AtlasPay | automatically |
| Crypto (USDT, TRX, TON, BNB) | automatically, through a separate crypto gateway |
| Tronado | automatically |

It also has a token and own settings per project, test mode, refunds, limits and fees, a dollar rate that follows the market, reports, and balances of every card and wallet.

The rate sources, AtlasPay and Tronado are for Iran (Toman). Card to card and crypto work anywhere, but card amounts are always in Toman.

It is one Go program with a SQLite file. It needs no other services.

## Start

You need Docker, a domain that points to the server, and a certificate for it.

```sh
git clone https://github.com/arenavak/armageddon-pay && cd armageddon-pay
mkdir -p data cert
# put fullchain.pem and privkey.pem in ./cert
sudo chown -R 10001 data cert
docker compose build
echo 'your-panel-password' | docker compose run --rm -T pay -set-password
echo 'public_url=https://pay.example.com:2098' | docker compose run --rm -T pay -set
docker compose up -d
```

Open `https://pay.example.com:2098` and sign in as `admin`. Then:

1. **Methods and rates**: enter the keys of the gateways you use.
2. **Cards**: add the cards that customers pay to.
3. **Settings**: enter the bot token and your Telegram ID, and change the username.
4. **Customize**: set your name, colours and time zone.
5. **Projects**: create a project and copy its token. It is shown once.

The panel's **API guide** page explains every call with examples.

## API in short

```sh
curl https://pay.example.com:2098/api/v1/payments \
  -H "Authorization: Bearer ap_..." -H "Content-Type: application/json" \
  -d '{"amount": "150000", "currency": "IRT", "method": "card", "order_id": "1001"}'
```

| Call | What it does |
|---|---|
| `POST /api/v1/payments` | start a payment |
| `GET /api/v1/payments/{id}` | its status |
| `GET /api/v1/balances` | balances of all methods |
| `GET /api/v1/balances/{method}` | `atlas`, `card`, `crypto` or `tronado` |
| `GET /api/v1/balances/card/{id}` | one card |

Balances need the option "May read balances" on the project. Banks offer no API, so a card's balance is what was recorded: payments, minus refunds, plus your corrections.

## Make it your own

**In the panel, page Customize** (applied at once): name of the service, main colours for light and dark, language code and writing direction, time zone, names of the payment methods, currencies, where the dollar rate comes from (also your own JSON address), addresses of AtlasPay and of the blockchain nodes, callback header names, how long receipts are kept, sign-in limits.

**In the folder `data/custom`** (read at start):

| File | What it changes |
|---|---|
| `texts.json` | any text of the panel and the bot, for other words or another language |
| `static/app.css`, `static/icon.svg`, ... | styles, icon and font |
| `tpl/cards.html`, `tpl/layout.html`, ... | whole pages; copy one from `tpl/` and change it |

For a translation, print all texts, fill in the ones you want and restart:

```sh
mkdir -p data/custom
docker compose run --rm -T pay -texts > data/custom/texts.json
docker compose restart pay
```

Texts you leave empty stay as they are. Keep marks such as `%s` and `%d`, in the same order. A text with other marks, or a page with a mistake in it, is skipped and named in the log, so a typo cannot stop the service. API error messages stay in English.

**In code**: put a file of your own next to the others and append to `extraCommands` (see `main.go`) to add a command, for example an importer for your old payments.

## Settings outside the panel

| Variable | Default | Meaning |
|---|---|---|
| `ARMPAY_DB` | `/data/armpay.db` | database file |
| `ARMPAY_LISTEN` | `:8095` | address to listen on |
| `ARMPAY_CERT`, `ARMPAY_KEY` | empty | certificate and key; with them the service speaks HTTPS itself. A renewed file is picked up within a minute, without a restart |
| `ARMPAY_TRUST_PROXY` | empty | set to `1` only behind a reverse proxy, to take the visitor's address from `X-Forwarded-For` |

## Keep it safe

- Keys, tokens and the password hash are in `data/armpay.db`. Never publish `data/` or `cert/`.
- Back up with `docker exec armageddon-pay sqlite3 /data/armpay.db ".backup /data/copy.db"`.

## Tests

```sh
go test ./...
```

All gateways, Telegram and the blockchains are simulated. No test touches real money.

## License

[MIT](LICENSE)
