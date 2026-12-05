# Анализ и восстановление алертов

Оба Helm-флага по умолчанию выключены. Компоненты используют namespace релиза Wall. Пользователи сохраняют существующие роли и scope Штурвала.

## Read-only

1. После push в `main` задача `planner` публикует протестированный образ с тегом `planner-sha-<commit>` в существующий GHCR-пакет Wall. Возьмите ссылку с digest из сводки задачи и укажите её в `analysis.image`. Для своего реестра используйте `docker build -f planner/Dockerfile -t <registry>/alert-wall-planner:<tag> .`.
2. Включите Shturval OIDC и scoped authorization. Создайте Secret, указанный в `analysis.secretName`, с ключами `planner-token` и `model-gateway-token`. Первый ключ — случайный общий токен Wall и планировщика. Второй даёт доступ к модели через внутренний шлюз.
3. Настройте `analysis.modelGateway` с адресом OpenAI-совместимого API, моделью вида `openai/<model>`, namespace, совпадающими labels подов шлюза и их портом. Для DNS с другими labels адаптируйте NetworkPolicy под свой кластер.
4. Включите `analysis.enabled`. Откройте Wall и разберите один алерт, группу или стек. В контекст уходят имена и состояние выбранных алертов, ограниченные метрики и, при настроенном пилоте, сводка об eligible Deployment. Отчёт и использованные доказательства сохраняются на отдельном PVC.

API Wall — `POST /api/analyses`, `GET /api/analyses/{id}` и, для восстановления, `POST /api/analyses/{id}/approve`. Доступ к сохранённому отчёту сохраняется у инициатора, пока действуют необходимые scope.

### OpenRouter в sion2k-cluster

Кластерный overlay задаёт бесплатную модель `openai/baidu/ernie-5.5-flash-preview:free`. Планировщик получает ключ из `openai-tokens`, поле `openrouter`. Secret `shturval-alert-wall-analysis` содержит только общий `planner-token`. Сетевое правило Cilium разрешает планировщику HTTPS до `openrouter.ai` и DNS-резолвинг этого имени.

### Ollama в sion2k-cluster

Для первого выката можно выбрать установленную локальную модель `qwen3:8b`. В `values-cluster.yaml` используйте параметры ниже и замените `<digest>` на digest из задачи `planner`.

```yaml
analysis:
  enabled: true
  image: ghcr.io/vutratenko/shturval-alert-wall@sha256:<digest>
  secretName: shturval-alert-wall-analysis
  modelGateway:
    url: http://openclaw-openclaw-stack-ollama.openclaw.svc:11434/v1
    model: openai/qwen3:8b
    namespace: openclaw
    podSelector:
      app.kubernetes.io/component: ollama
      app.kubernetes.io/instance: openclaw
    port: 11434
remediation:
  enabled: false
```

Для локального Ollama значение `model-gateway-token` может быть `ollama`. Secret создаётся в namespace `shturval-alert-wall`, а `planner-token` должен быть случайным. Для другой модели на том же сервисе поменяйте только `model`, сохранив префикс `openai/`. Облачные модели обрабатывают контекст алертов вне кластера. [Совместимость Ollama с OpenAI API](https://docs.ollama.com/api/openai-compatibility)

## Пилот RW

Исполнитель пилота подключается к API того кластера, в котором работает Wall. Установите `remediation.cluster` в его канонический ID в Штурвале. Для read-only анализа доступно несколько кластеров. Для перезапуска конфиг ограничивает один кластер, один namespace и именованный список Deployments.

1. В тестовом namespace выберите Deployment с RollingUpdate, минимум двумя репликами и `maxUnavailable` не больше одной реплики. Укажите его в `remediation.deployments`. Если рабочая нагрузка под управлением GitOps, проверьте, как он обрабатывает аннотацию `alert-wall.shturval.tech/restart-request`.
2. Доверенный monitoring pipeline должен проставлять `alert_wall_restart_deployment` только для алертов с подтверждённой связью с этим Deployment. Защитите этот label и канонические `cluster` и `namespace` от подмены источниками алертов.
3. Сверьте `remediation.identity.users` (OIDC `sub` → Kubernetes username) и `remediation.identity.groups` (claim Штурвала → Kubernetes group) с реальной пользовательской идентичностью в этом кластере. Укажите только соответствия, проверенные по штатному доступу оператора. При изменении отображения обновите настройки. SAR проверяет `get` и `patch` именно для этой идентичности и этого Deployment.
4. Укажите Secret с ключом `executor-token`, отдельным от токена планировщика. В `remediation.apiCIDRs` и `apiPorts` укажите только адреса и порты API, которые видит CNI. Для admission policy требуется Kubernetes 1.30+.
5. Включите `remediation.enabled` на тестовом Штурвале. Проверьте с учётной записью на чтение и с учётной записью оператора. Сверьте, что разрешённый запрос изменил только аннотацию Pod template и что admission policy под текущей версией Kubernetes прошла проверку типов. Проверьте недоступность Kubernetes API из Pod планировщика через действующую сетевую политику.

В интерфейсе подтверждение относится к одному Deployment и действует десять минут. Закрытие вкладки не отзывает принятую заявку. При неопределённом исходе Wall сверяет аннотацию заявки с Kubernetes. Повторный клик возвращает текущий статус, а повторную запись после таймаута система не отправляет. Результат rollout и состояние алерта показаны отдельно.

Для остановки пилота выключите `remediation.enabled`. PVC анализа остаётся в релизе при включённом `analysis.enabled`. Сохраните резервную копию перед удалением PVC или отключением анализа через GitOps-приложение с prune.

## Пошаговое read-only расследование

Разбор с инструментами включается отдельно от текущего анализа. В пилоте используйте namespace `alert-wall-investigation-pilot` в `sion2k-cluster`. Разворачивайте тестовые HPA и Pod только в этом namespace и направляйте их алерты в тестовый маршрут без внешних уведомлений. У пилотного пользователя должна быть существующая роль Штурвала с доступом к тестовому namespace. Алерты другого scope продолжают разбираться по данным мониторинга.

1. Опубликуйте образы Wall и планировщика через CI с выключенным `analysis.investigation.enabled`. Закрепите digest планировщика из той же ревизии в `analysis.image`.
2. Сверьте `analysis.investigation.identity.users` (OIDC `sub` → Kubernetes username) и `identity.groups` (claims → Kubernetes groups) с реальной учётной записью оператора. Группы и имя Kubernetes проверьте через `kubectl auth whoami` под этой учётной записью. Пользовательские роли в пилоте используют существующие пермишены Штурвала.
3. Создайте Secret `shturval-alert-wall-reader` с отдельным случайным `reader-token`. Укажите API CIDR и порты, видимые CNI для Kubernetes API, и настройте Helm. Пример структуры есть в `charts/shturval-alert-wall/tests/investigation-values.yaml`. Тестовые значения идентичности и адреса API замените проверенными значениями.
4. Сначала включите `readerEnabled`. Проверьте право ServiceAccount на безопасные чтения в пилоте и отказ при чтении Secret, записи Deployment и обращении к другому namespace. После этого включите `enabled` для новых расследований. `remediation.enabled` оставьте выключенным.
5. Проверьте HPA → Deployment → ReplicaSet → Pod, отображение источников, отказ при отзыве прав и частичный результат при ошибке модели. Проверку начинайте в браузере от имени пилотного пользователя.

Для отката выключите только `analysis.investigation.enabled`. При сохранённом `readerEnabled` Wall может перепроверять доступ к уже собранным доказательствам. Существующий PVC используется в обоих режимах.
