<div align="center">

<img src="docs/screenshots/logo.png" width="112" alt="Логотип ITG Ray" />

# ITG Ray

**Быстрый современный VLESS VPN-клиент для Linux и Windows.**

Построен на [sing-box](https://github.com/SagerNet/sing-box) и [Xray-core](https://github.com/XTLS/Xray-core), в аккуратной обёртке Electron — с привилегированным хелпером, чтобы GUI никогда не запускался от root.

[![License](https://img.shields.io/badge/license-GPL--3.0-blue.svg)](LICENSE)
[![Platform](https://img.shields.io/badge/platform-Linux%20%7C%20Windows-8a63d2)](https://github.com/IvanTopGaming/ITG_Ray/releases)
[![Release](https://img.shields.io/badge/release-v0.2.0--beta.1-f59e0b)](https://github.com/IvanTopGaming/ITG_Ray/releases)
[![CI](https://github.com/IvanTopGaming/ITG_Ray/actions/workflows/ci.yml/badge.svg)](https://github.com/IvanTopGaming/ITG_Ray/actions/workflows/ci.yml)

[English](README.md) · **Русский**

<img src="docs/screenshots/main.ru.png" width="840" alt="Панель ITG Ray" />

</div>

## ✨ Возможности

| | |
| --- | --- |
| 🌐 **VLESS + подписки** | Добавляй серверы по `vless://`-ссылкам или URL подписок, с авто-обновлением. |
| 🛡️ **Режим TUN** | Системный туннель с FakeIP DNS. На выбор три стека: System (по умолчанию), Mixed и gVisor. |
| 🧩 **Режим системного прокси** | Лёгкая альтернатива — просто выставляет прокси ОС. |
| 🧭 **Правила маршрутизации** | Drag-and-drop редактор — домены, IP, GeoIP/Geosite, приложения → proxy / direct / block или через конкретный сервер. |
| 🔀 **Режимы маршрутизации** | Мгновенно переключай «По правилам» / «Всё через прокси» / «Всё напрямую» — в приложении или из трея, без переподключения. |
| 📦 **Правила провайдера** | Открой правило из подписки, чтобы посмотреть условия и сервер. Такие правила доступны только для чтения, идут после твоих и используют только серверы этой подписки. |
| 🔌 **Локальные инбаунды** | SOCKS `127.0.0.1:1080` и HTTP `127.0.0.1:8888` доступны даже в TUN. |
| 📊 **Статистика** | Трафик по приложениям, правилам и маршрутам за сегодня / 7 / 30 дней, плюс живые соединения с созданием правила в один клик. Хранятся только агрегаты. |
| 🔎 **Наблюдаемость** | Живые логи ядер, ручной замер задержки TCP и уведомления об обновлениях. При прямой проверке сервер видит твой реальный IP. |
| 🗂️ **Управление из трея** | Подключение, выбор сервера, режим и обновление подписок прямо из трея. |
| 🔒 **Разделение привилегий** | Root-хелпер владеет туннелем; GUI общается с ним по локальному API. |
| 🌍 **Двуязычный интерфейс** | Английский и русский. |

## 🖼️ Скриншоты

<div align="center">

| Серверы | Правила маршрутизации |
| :---: | :---: |
| <img src="docs/screenshots/servers.ru.png" width="420" alt="Серверы" /> | <img src="docs/screenshots/routing.ru.png" width="420" alt="Правила маршрутизации" /> |

| Статистика |
| :---: |
| <img src="docs/screenshots/stats.ru.png" width="840" alt="Статистика" /> |

</div>

<sub>На скриншотах — демо-серверы, реальные адреса не показаны.</sub>

## 📦 Установка

### 🐧 Linux

- **Arch Linux (AUR)**
  ```bash
  yay -S itgray-bin
  sudo systemctl enable --now itgray-helper.service
  ```
- **AppImage** — скачай `ITGRay-<version>.AppImage` со страницы
  [Releases](https://github.com/IvanTopGaming/ITG_Ray/releases), сделай
  исполняемым и запусти. Режиму TUN нужен хелпер как systemd-сервис — для TUN
  рекомендуется установка через AUR / tarball.

### 🪟 Windows

Скачай и запусти `ITGRay-Setup-<version>.exe` со страницы
[Releases](https://github.com/IvanTopGaming/ITG_Ray/releases). Установщик
кладёт хелпер и драйвер Wintun. При первом запуске ITG Ray предложит установить
сервис хелпера (один запрос UAC), а после обновления приложения — так же обновить
хелпер.

## 🔨 Сборка из исходников

> Требуется: **Go 1.27+**, **Node.js 22.22.2+ (22.x), 24.15+ (24.x) или 26+**, npm. Для кросс-сборки установщика
> Windows дополнительно нужен **wine**.

```bash
git clone https://github.com/IvanTopGaming/ITG_Ray
cd ITG_Ray
(cd cmd/itgray-electron && npm ci && cd frontend && npm ci)
bash scripts/build-linux.sh     # AppImage + бинарники в dist/
bash scripts/build-windows.sh   # NSIS-установщик (кросс-сборка с Linux)
```

## 🏗️ Архитектура

```
┌──────────────┐   IPC    ┌──────────┐  HTTP/unix   ┌─────────────────────────┐
│  Electron UI │ ───────▶ │  bridge  │ ───────────▶ │  itgray-helper (root)   │
└──────────────┘          └──────────┘              │  systemd / win service  │
                                                    └───────────┬─────────────┘
                                                                │ spawns
                                                        sing-box / xray
```

Хелпер владеет всем привилегированным (TUN-интерфейс, маршруты, DNS). GUI
общается с ним по локальному API и может перезапускаться независимо —
**активный туннель переживает перезапуск GUI**.

## 📄 Лицензия

[GPL-3.0](LICENSE) © IvanTopGaming. Сторонние компоненты перечислены в
[docs/THIRD_PARTY.md](docs/THIRD_PARTY.md).
