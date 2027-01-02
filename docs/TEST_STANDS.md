# Справочник стендов для разработчиков

Для обычных изменений сначала выбирайте [офлайн-проверки](TEST_PLAN.md#офлайн-проверки-перед-push). Ни тесты с фейками, ни этот справочник не разрешают запуск Herdr. История и критерии хранятся в [тест-плане](TEST_PLAN.md), детали popup и результаты — в [протоколе popup](POPUP_STAND.md).

## Перед любой live-попыткой

Запускает **только пользователь**, после отдельного явного допуска. Из корня согласованного чистого checkout подготовить карточку: полный SHA ревизии, манифест tracked и nonignored untracked входов и хеши физических инструментов до/после; полный argv с согласованной внешней обёрткой; версии, ОС, TTY/PTY; ожидаемые файлы, метаданные и процессы; backup по сценарию; дедлайн, критерии readback и cleanup. Подтвердить свежий приватный профиль, отдельные HOME/XDG/TMP, проверяемые сокеты/peer своих серверов и реальные границы файловой/сетевой изоляции. Отсутствие такой возможности или недоказанное предусловие — стоп, не обход.

В шаблонах `HERDR`, `GO`, `GIT`, `PYTHON` — согласованные физические абсолютные исполняемые файлы, `REV` — полный SHA checkout, `SHA` — доверенный SHA-256 Herdr, `JOIN` — путь от координатора **этого** прогона. `APPROVED_NETWORK_PROFILE` — отдельно проверенный профиль сетевой обёртки. Ничего не брать автоматически из реальных профилей, настроек или credentials. `SCENARIO` заменяется конкретным значением. Шаблоны ниже показывают CLI, а не готовый запуск без изоляции. Не устанавливать инструменты и не применять `sudo` ради прохождения.

Обычная историческая база — Herdr 0.9.5; сверять фактические бинарник, сервер и протокол по сценарию. Ранние драйверы и Go-стенд опираются на macOS Apple Silicon, системный shell и приватные корни в `/tmp` или `/private/tmp`. Общие пути используют `/usr/bin:/bin`, `/bin/sh`; Git-фикстуры проверяют Apple Developer Tools (`/usr/bin/xcode-select`, `/usr/bin/git`), пишут только в синтетические checkout без remote. Python ≥3.11 для набора и popup. Не считать Linux, иной terminal или другой layout инструментов проверенной заменой.

## Действующие точки входа

- [`check_go_hooks.py`](../scripts/check_go_hooks.py) — Go-хуки, readback и CLI в свежих сессиях: `python3 -B scripts/check_go_hooks.py "$HERDR" "$GO" --scenario SCENARIO`. `smoke` (по умолчанию), `startup`, `linked`, `burst` — доставка событий, restore, Worktree и сходимость; `refresh`, `clear`, `clear-cli`, `clear-cycle` — записи в выбранных сессиях, A/B и поздний writer; `doctor` — проверка отчёта. Без `--pty` — Darwin arm64, Ghostty с TTY вне Herdr. Для каждого сценария выбирать свой [протокол и ожидаемые эффекты](TEST_PLAN.md), не запускать весь список по инерции.
- Reset: `python3 -B scripts/check_go_hooks.py "$HERDR" "$GO" --scenario reset --pty`. Сверять prompt, отмену и два подтверждения, A/B, TOML и registry по [критериям 0.2.0](TEST_PLAN.md#020-распределение-и-приёмка) и [протоколу Reset](TEST_PLAN.md#reset-45-план-проверок). Второе подтверждение может изменить назначения; no-op допустим только при неизменном readback. Вариант без PTY существует в parser и истории, но не заменяет утверждённый путь. Setup: `python3 -B scripts/check_go_hooks.py "$HERDR" "$GO" --scenario setup --pty` — только полная [матрица Setup и Resetup](TEST_PLAN.md#465--стенд-setup-и-resetup), включая guards, drift, validator, контроль временного TOML и Refresh. Для обоих нужен Darwin arm64 и доступный приватный PTY. `--pty` не допускается для других сценариев, для Setup обязателен. Отказ PTY — стоп, не смена режима.
- [`manual_popup.py`](../scripts/manual_popup.py) — ручная UX-сцена Change Badge в обычном Ghostty на Darwin, с тремя TTY и вне Herdr. Шаблон: `/usr/bin/sandbox-exec -f "$APPROVED_NETWORK_PROFILE" "$PYTHON" -B scripts/manual_popup.py --herdr "$HERDR" --revision "$REV" --approved-offline-live`. `--observe-picker` — только отдельно согласованное наблюдение RSS/выхода. Go 1.26.1 жёстко задан по пути `/opt/homebrew/Cellar/go/1.26.1/libexec/bin/go`, без CLI-переопределения; проверяются инструменты и их SHA. Apple Git и Developer Tools обязательны. Сцена создаёт временную регистрацию и метаданные; ручные наблюдения и postcheck — разные свидетельства.

## Исторические и демонстрационные CLI

Все строки запускаются только пользователем в согласованной среде. Здесь `python3 -B scripts/<файл> "$HERDR"` — общий базовый argv для каждой строки; дополнительные параметры указаны отдельно.

| Вход | Назначение, особые условия и эффекты |
|---|---|
| [`check_sessions.py`](../scripts/check_sessions.py) | A/B API на Darwin arm64, без TUI или регистрации. Создаёт временные серверы и проверяет изоляцию синтетических объектов. Общий `Session` для других стендов. |
| [`check_hooks.py`](../scripts/check_hooks.py) | Старый event-hook probe на Darwin arm64: локальное link, временные записи и сверка журнала. `--stress` добавляет bursts и намеренно пропущенный reconcile. Не штатный install. |
| [`check_lifecycle.py`](../scripts/check_lifecycle.py) | Startup/restore/disable и выход на Darwin arm64 в Ghostty; временный registry и metadata. Не доказывает барьер для уже начатых обработчиков. |
| [`check_clients.py`](../scripts/check_clients.py) | Координатор двух TUI-клиентов в Ghostty. Для каждой согласованной вкладки добавить `--join "$JOIN" --role A` или `--join "$JOIN" --role B`; параметры только вместе. Peer/journal/readback и подтверждение detach/reap не заменяют визуальные наблюдения. |
| [`check_conflicts.py`](../scripts/check_conflicts.py) | Живой контракт метаданных Herdr без регистрации плагина: перезапись, `null`, границы ёмкости и намеренная потеря жертвенного ключа при stale read. Только синтетическая сессия через lifecycle-драйвер; никогда не направлять на реальные метаданные. |
| [`check_popup.py`](../scripts/check_popup.py) | Синтетический native popup с временным link: Esc/confirm, либо отдельный запуск с `--busy` для отказа дубликату. Независимый readback/выход; не production picker или автоматический визуальный вердикт. Использует lifecycle/Ghostty. |
| [`check_uninstall.py`](../scripts/check_uninstall.py) | **Локальный unlink**, поздний hook и внешняя очистка до/после. Проверять readback и выход обработчика; не штатный uninstall. Использует lifecycle. |
| [`check_worktrees.py`](../scripts/check_worktrees.py) | Primary/linked, reopen и отказ закрытия последнего primary; временный Git, метки и topology readback. Использует lifecycle/Ghostty и Apple Developer Tools. |
| [`preview_badges.py`](../scripts/preview_badges.py) | Демонстрация sidebar с синтетическими агентами, без продукта; Darwin arm64 и TTY. `--mode marker` (по умолчанию) или `--mode colored-label`; `--scene small` (по умолчанию) или `--scene scale` (только с `marker`); `--variant A`, `B`, `C` или `D` только для `scale`. Сцена может создавать временный Git; визуальный вердикт ручной. |

## Остановленный автоматический popup

[`check_production_popup.py`](../scripts/check_production_popup.py) сохранён, но **не предлагать как обычную замену ручной сцене**. Для нового отдельно одобренного прогона на Darwin вне Herdr нужны Python с `kqueue`, PTY, libproc, физический Apple Git из Developer Tools и проверенная внешняя изоляция. CLI из parser:

```sh
"$PYTHON" -E -S -B scripts/check_production_popup.py \
  --herdr "$HERDR" --go "$GO" --git "$GIT" --revision "$REV" \
  --herdr-sha "$SHA" --approved-offline-live
```

Флаг у обоих popup launcher лишь подтверждает допуск и внешнюю сетевую изоляцию. Автостенд создаёт временные A/B, два TUI-клиента к A, синтетический Git, registry, метаданные и ограниченный журнал. Исторические прогоны дали FAIL, включая неподтверждённый cleanup; отсутствие сокета или позднего кадра не доказывает выход. Фейки покрывают части автоматики, но не подтверждают её live-работу. См. [протокол и результаты](POPUP_STAND.md).

## Внутренние файлы — не отдельные команды

| Файл | Поддерживаемый caller и роль |
|---|---|
| [`check_clear_cycle.py`](../scripts/check_clear_cycle.py) | `check_go_hooks.py --scenario clear-cycle`; внутренний admission gate может выполнить `execve`, отдельный запуск worker не поддерживается. |
| [`check_reset.py`](../scripts/check_reset.py) | Reset через `check_go_hooks.py`; ввод только после строгой проверки prompt, A/B и cleanup. Helpers использует Setup. |
| [`check_setup.py`](../scripts/check_setup.py) | Setup через `check_go_hooks.py --scenario setup --pty`; native validator и контролируемые временные файловые эффекты. |
| [`popup_exit.py`](../scripts/popup_exit.py) | Оба production popup launcher; Darwin identity и свидетельство выхода одного picker, не посылает ему сигналы. |
| [`popup_journal.py`](../scripts/popup_journal.py) | Автостенд; ограниченные записи во временный профиль, отказ при потере evidence. |
| [`popup_screen.py`](../scripts/popup_screen.py) | Автостенд; распознаёт только поддерживаемые кадры, неизвестный кадр не разрешает ввод. |

[Popup fixture](../testdata/popup/herdr-plugin.toml) — вход launcher и офлайн-тестов, не рецепт регистрации и не корневой манифест.

## Остановка и отчёт

Стенды могут писать во временные Git/TOML/registry/metadata, останавливать собственных детей и удалять свою проверенную рабочую директорию. Сверять identity корня, процессов и сокетов, завершение/reap, конечные состояния и cleanup по протоколу конкретной сцены. При отказе, таймауте, несовпадении, спорной уборке или сохранённом профиле — стоп; **не продолжать, не удалять вручную, не переиспользовать профиль**. Отдельно записать наблюдения пользователя, sanitised exit/классы вывода, launcher evidence и независимые проверки; недоказанное — UNKNOWN, не PASS. Не переносить исторические разовые разрешения.

Vendor, `GIT_ALLOW_PROTOCOL`, приватный env и флаги не обеспечивают sandbox; просмотр кода не доказывает отсутствие внешних соединений или файловых эффектов всех потомков. Установку, штатные install/uninstall и Marketplace эти стенды не подтверждают. Для штатной приёмки действует [отдельный протокол](TEST_PLAN.md#приёмка-штатной-установки-и-выпуска).
