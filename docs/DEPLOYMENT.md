# Развёртывание без контейнеров на 2–3 ВМ

Это инструкция для выполнения на настоящих ВМ. Локальный demo.py не заменяет требуемую заданием демонстрацию нескольких машин.

## Схема стенда

Пример адресов; заменить своими адресами приватной сети/VPN:

| ВМ | Адрес | Роли |
|---|---|---|
| vm1 | 10.10.0.11 | Контроллер :8080 + агент node1 :9091 |
| vm2 | 10.10.0.12 | Агент node2 :9091 |
| vm3, опционально | 10.10.0.13 | Агент node3 :9091, добавляем во время демонстрации |

Нужны Ubuntu/Debian с systemd, SSH и sudo, приватная связность между ВМ. Для учебного стенда начните с 1 vCPU и 1 ГБ RAM на ВМ. Workload слушают только loopback и не требуют входящих правил firewall. На целевых ВМ Go и Python не обязательны: запускаются готовые Go-бинарники. Python полезен на ноутбуке для генерации нагрузки.

## 1. Собрать и передать

На машине разработки:

```sh
make check
make linux
# В примере ВМ x86_64. Для aarch64 выбрать arm64-бинарник.
ssh user@VM1 'mkdir -p ~/barecluster'
scp -r deploy config dist user@VM1:~/barecluster/
ssh user@VM2 'mkdir -p ~/barecluster'
scp -r deploy config dist user@VM2:~/barecluster/
```

SSH-адреса `VM1`/`VM2` могут быть публичными, а внутренняя связь приложений использует адреса из таблицы. Проверьте `uname -m` на каждой ВМ. Для третьей ВМ повторить копирование.

## 2. Задать общий токен

На ноутбуке создать один секрет:

```sh
openssl rand -hex 32
```

Это значение вручную внести в `CLUSTER_TOKEN` каждого env-файла. Не добавлять секреты в GitHub, скриншоты или отчёт. Env-файлы установщик создаёт с mode 0600. Оставленный placeholder `REPLACE_...` не позволяет сервису стартовать.

## 3. Установить контроллер на vm1

```sh
cd ~/barecluster
sudo sh deploy/install.sh controller dist/barecluster-linux-amd64
sudoedit /etc/barecluster/controller.env
```

Содержимое:

```ini
CLUSTER_TOKEN=ВАШ_ОДИНАКОВЫЙ_СЕКРЕТ_НА_ВСЕХ_ВМ
LISTEN=10.10.0.11:8080
```

`/etc/barecluster/services.json` уже содержит 3 реплики demo и абсолютный путь бинарника. Изменять исходный bootstrap после первого старта недостаточно: дальнейшие изменения делаются API. Состояние хранится в `/var/lib/barecluster-controller/state.json`.

```sh
sudo systemctl enable --now barecluster-controller
sudo systemctl status barecluster-controller --no-pager
```

До запуска агентов `/status` покажет desired=3, healthy=0.

## 4. Установить агентов

На **каждой** рабочей ноде, включая vm1:

```sh
cd ~/barecluster
sudo sh deploy/install.sh agent dist/barecluster-linux-amd64
sudoedit /etc/barecluster/agent.env
```

Пример для vm2:

```ini
CLUSTER_TOKEN=ВАШ_ОДИНАКОВЫЙ_СЕКРЕТ_НА_ВСЕХ_ВМ
NODE_ID=node2
LISTEN=10.10.0.12:9091
ADVERTISE=http://10.10.0.12:9091
CONTROLLER=http://10.10.0.11:8080
```

Для vm1 — node1 и адрес `10.10.0.11`; для vm3 — node3 и `10.10.0.13`. ID должны быть уникальны.

```sh
sudo systemctl enable --now barecluster-agent
sudo systemctl status barecluster-agent --no-pager
sudo journalctl -u barecluster-agent -n 30 --no-pager
```

Агенты сами зарегистрируются, контроллер запустит 3 процесса и распределит их как 2+1 на двух нодах. Конфигурация запуска каждого процесса поступает из контроллера; на нодах присутствуют бинарник и настройки самого агента.

## 5. Закрыть прямой доступ

Нужны следующие правила приватной сети/security group:

| Назначение | Кто может подключаться |
|---|---|
| TCP 22 | Ваш административный адрес |
| vm1 TCP 8080 | Агенты, администратор и клиенты gateway из доверенной сети |
| Ноды TCP 9091 | Только vm1 (контроллер) |
| Все остальные входящие | Запрет |

Не открывайте 9091 в Интернет. Привязка агента к приватному IP дополнительно исключает публичный listener. Правила применяются в панели провайдера или firewall ОС; сначала обеспечьте SSH-доступ, чтобы не потерять соединение. Конкретный firewall зависит от имеющейся сети, установщик его не меняет.

Проверить с контроллера:

```sh
export CLUSTER_TOKEN=ВАШ_СЕКРЕТ
curl --fail -H "Authorization: Bearer $CLUSTER_TOKEN" http://10.10.0.12:9091/replicas
```

Из внешней сети подключение к IP ноды:9091 должно завершиться неудачей. Нельзя считать проверку 401 доказательством закрытого сетевого доступа: это проверяет только авторизацию.

Для обращения с ноутбука без открытия API наружу:

```sh
ssh -N -L 8080:10.10.0.11:8080 user@VM1
```

Затем использовать `http://127.0.0.1:8080` на ноутбуке.

## 6. Проверить и показать

```sh
export CLUSTER_TOKEN=ВАШ_СЕКРЕТ
curl --fail -H "Authorization: Bearer $CLUSTER_TOKEN" http://10.10.0.11:8080/status
curl --fail 'http://10.10.0.11:8080/proxy/demo/work?ms=100'
```

Далее выполнить [сценарии сдачи](DEMO.md). Сохранять JSON `/status` до и после каждого события. На двух ВМ для добавления ноды можно выключить агент vm2, затем вернуть его и увеличить desired; на трёх ВМ демонстрируется именно новый ID node3. Проверка выключения хоста должна выполняться выключением vm2 через панель/`shutdown`, а не только остановкой агента.

Диагностика: `journalctl -u barecluster-controller -f`, `journalctl -u barecluster-agent -f`, `ss -lntp`. Удаление стенда: сначала отключить autoscale, scale=0, затем `systemctl disable --now` для обоих юнитов. Не удалять state.json работающего контроллера.
