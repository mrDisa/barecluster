# Сценарий защиты

## Подготовка

Выполнить DEPLOYMENT.md. Открыть терминал с `CLUSTER_TOKEN`, настроить SSH-туннель к контроллеру и сохранить функцию:

```sh
export API=http://127.0.0.1:8080
status() { curl --fail -sS -H "Authorization: Bearer $CLUSTER_TOKEN" "$API/status"; }
scale() { curl --fail -sS -H "Authorization: Bearer $CLUSTER_TOKEN" \
  -H 'Content-Type: application/json' -X POST -d "{\"replicas\":$1}" "$API/services/demo/scale"; }
status
```

Для наглядного вывода использовать `status | python3 -m json.tool` или jq, если установлены. Сервис из bootstrap имеет autoscale=false, чтобы ручные сценарии были предсказуемыми. После событий подождать несколько циклов: healthy должен стать равен desired.

## Обязательные кейсы

| № | Действие | Что показать |
|---|---|---|
| 1 | Запустить контроллер и агентов | desired=3, healthy=3; уникальные ID, PID, uptime; размещение 2+1 |
| 2 | `scale 5` | desired=5, затем healthy=5, распределение 3+2 |
| 3 | `scale 2` | desired=2, затем healthy=2; ненужные процессы завершены |
| 4 | Выключить vm2 | node2 online=false, её реплики unhealthy; оставшаяся нода поднимает замены до healthy=2 |
| 5 | Вернуть vm2; на ней завершить один workload через `sudo kill -9 PID` | Событие disappeared и новая реплика с другим ID/PID; healthy восстановлен |
| 6 | Запустить агент node3 на третьей ВМ и выполнить `scale 6` | Нода зарегистрировалась; 2+2+2 процесса. Для двух ВМ вернуть node2 и scale=4 → 2+2 |
| 7 | Несколько запросов `curl "$API/proxy/demo/work?ms=100"` | Разные replica_id/node_id, доступ к ресурсам через gateway |
| 8 | Перезапустить `barecluster-controller` через systemctl | Desired сохранился; работающие процессы обнаружены заново, ID прежние |

При `Restart=always` команда `systemctl kill` агента вызовет его перезапуск; для длительного отсутствия агента использовать `systemctl stop`, а для кейса потери хоста — выключить vm2. Контроллер находится на vm1: отключать её для проверки потери рабочей ноды нельзя без одновременной потери gateway.

PID брать из `/status` и применять команду на **той ноде**, где находится реплика. Новый ID при восстановлении ожидаем: это новый процесс. Offline-ноды остаются в карте с последней известной информацией, чтобы отказ был виден.

## Автомасштабирование

Включить политику, не меняя launch-конфигурацию:

```sh
curl --fail -H "Authorization: Bearer $CLUSTER_TOKEN" -H 'Content-Type: application/json' \
  -X PUT "$API/services/demo" -d '{
    "replicas":2,
    "launch":{"executable":"/opt/barecluster/barecluster","args":["workload"]},
    "autoscale":{"enabled":true,"min":2,"max":6,"target_inflight":2}
  }'
python3 scripts/load.py --url "$API/proxy/demo/work?ms=1000" --clients 24 --seconds 30
```

Параллельно наблюдать `/status`: inflight увеличится, desired вырастет до max. После окончания нагрузки desired постепенно уменьшается до min, приблизительно по одной реплике за 8 секунд в исправном кластере. Метрика — одновременно обрабатываемые запросы, а не CPU.

Для остановки отключить autoscale и задать ноль:

```sh
curl --fail -H "Authorization: Bearer $CLUSTER_TOKEN" -H 'Content-Type: application/json' \
  -X PUT "$API/services/demo" -d '{"replicas":0,
    "launch":{"executable":"/opt/barecluster/barecluster","args":["workload"]}}'
```

## Что приложить к работе

1. Ссылку на GitHub и SHA проверенного commit.
2. Схему ВМ и перечень ролей/приватных адресов.
3. Скриншоты или видео обязательных сценариев и JSON `/status` до/после событий, включая выключение реальной ВМ.
4. Вывод `make check`, локальной демонстрации и статусы systemd на ВМ.
5. Краткое объяснение ограничений: один контроллер, нет quorum/fencing, возможны краткие ошибки запросов при падении.

В репозитории есть автоматический локальный аналог сценариев: `make demo`. Он дополнительно проверяет 401 без токена, очистку дочернего процесса после SIGKILL агента, сохранение ID при рестарте контроллера, автоскейл вверх/вниз и остановку до нуля. JSON и логи находятся в игнорируемом `artifacts/demo/`. Локальные результаты не следует подписывать как результаты стенда из нескольких ВМ.
