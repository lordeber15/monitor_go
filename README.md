# Monitoreo de Servidor

Panel web de observabilidad en tiempo real, escrito en **Go**. Es un solo binario con el frontend embebido, pensado para exponerse a internet detrás de nginx.

- **Servidor**: CPU, memoria, swap, discos, red y **GPU NVIDIA** (opcional). Datos en vivo e historial de 1 h a 30 días.
- **Contenedores**: CPU, memoria, red, disco y salud de cada contenedor, con su historial.
- **Espacio de Docker**: caché de build, imágenes y contenedores (como `docker system df`), con cuánto se puede liberar, el comando para hacerlo e historial.
- **Alertas**: umbrales configurables desde la web, avisos por **Telegram**, historial de alertas y auditoría de accesos.

## Arquitectura

```
Internet ─HTTPS─> nginx ─> 127.0.0.1:3900  monitoreo (Go, sin root, solo lectura)
                                 │  ├─ tcp://127.0.0.1:2375  socket-proxy (solo lectura) ─> docker.sock
                                 │  └─ nvidia-smi (opcional, solo con docker-compose.gpu.yml)
                                 └─ PostgreSQL externo (usuarios, sesiones, alertas, historial)
```

## Comandos de ejecución (resumen)

| Escenario | Comando |
|---|---|
| **Servidor sin GPU** | `docker compose up -d --build` |
| **Servidor con GPU NVIDIA** | `docker compose -f docker-compose.yml -f docker-compose.gpu.yml up -d --build` |
| **PC local (Docker Desktop)** | `docker compose -f docker-compose.local.yml up -d --build` |
| **PC local con GPU NVIDIA** | `docker compose -f docker-compose.local.yml -f docker-compose.gpu.yml up -d --build` |

> Use siempre la **misma combinación de `-f`** en todos los comandos (`logs`, `ps`, `down`, etc.) del escenario que eligió. Por ejemplo, con GPU: `docker compose -f docker-compose.yml -f docker-compose.gpu.yml logs -f monitoreo`.

> `docker-compose.yml` (producción) usa `network_mode: host` y no funciona desde Windows/Mac con Docker Desktop: ahí use `docker-compose.local.yml`.

## Despliegue en producción

### 1. Base de datos (en su PostgreSQL existente)
```sql
CREATE USER monitoreo_app WITH PASSWORD '...';
CREATE DATABASE monitoreo OWNER monitoreo_app;
```
Las tablas se crean solas al arrancar, dentro de `POSTGRES_SCHEMA`.

### 2. Configuración
```bash
cp .env.example .env
chmod 600 .env
nano .env          # complete POSTGRES_*, ADMIN_PASSWORD y TELEGRAM_*
```

### 3. Levantar
```bash
# Sin GPU
docker compose up -d --build

# Con GPU NVIDIA (ver sección "GPU NVIDIA")
docker compose -f docker-compose.yml -f docker-compose.gpu.yml up -d --build
```
Compruebe que arrancó bien:
```bash
docker compose ps                 # ambos contenedores "Up", monitoreo "(healthy)"
docker compose logs -f monitoreo  # debe decir "conectado a ..." y "Monitoreo escuchando en 127.0.0.1:3900"
curl -s http://127.0.0.1:3900/healthz   # responde: ok
```

### 4. nginx
Copie `deploy/nginx-monitoreo.conf`, ajuste el dominio y los certificados, y recargue:
```bash
sudo cp deploy/nginx-monitoreo.conf /etc/nginx/sites-available/monitoreo
sudo ln -s /etc/nginx/sites-available/monitoreo /etc/nginx/sites-enabled/
sudo nginx -t && sudo systemctl reload nginx
```

### 5. Primer ingreso
Entre por `https://su-dominio`, inicie sesión con `ADMIN_USER` / `ADMIN_PASSWORD` y cambie la contraseña (es obligatorio). Después puede **borrar `ADMIN_PASSWORD` del `.env`**.

## Operación diaria

Los ejemplos son para el servidor sin GPU; con GPU agregue `-f docker-compose.yml -f docker-compose.gpu.yml` después de `docker compose`.

| Tarea | Comando |
|---|---|
| Ver estado | `docker compose ps` |
| Ver logs en vivo | `docker compose logs -f monitoreo` |
| Últimas 100 líneas de log | `docker compose logs --tail 100 monitoreo` |
| Reiniciar | `docker compose restart monitoreo` |
| Aplicar cambios del `.env` | `docker compose up -d` (recrea el contenedor con la nueva configuración) |
| Actualizar a una nueva versión del código | `git pull && docker compose up -d --build` |
| Detener (conserva los datos en Postgres) | `docker compose down` |
| Uso de memoria/CPU del monitor | `docker stats --no-stream monitoreo monitoreo-socket-proxy` |
| Comprobar que responde | `curl -s http://127.0.0.1:3900/healthz` |

El historial, los usuarios, las alertas y la configuración viven en PostgreSQL: `down`, `up --build` o reiniciar no pierden nada.

### Telegram
1. Cree un bot con **@BotFather** y copie el token.
2. Escríbale al bot (o agréguelo a un grupo) y obtenga el `chat_id` en `https://api.telegram.org/bot<TOKEN>/getUpdates`.
3. En el `.env`: `TELEGRAM_ENABLED=true`, `TELEGRAM_BOT_TOKEN`, `TELEGRAM_CHAT_ID`.
4. Aplique con `docker compose up -d` y use **Alertas → Enviar prueba**.

### Recuperar el acceso (contraseña olvidada o cuenta bloqueada)
```bash
nano .env      # ADMIN_RESET_PASSWORD=true  y  ADMIN_PASSWORD=<nueva temporal>
docker compose up -d
# entre con la contraseña temporal; se le pedirá cambiarla
nano .env      # vuelva a ADMIN_RESET_PASSWORD=false y borre ADMIN_PASSWORD
docker compose up -d
```
El reinicio desbloquea la cuenta y cierra todas las sesiones abiertas.

## Seguridad

| Medida | Detalle |
|---|---|
| Login | Un solo administrador. Contraseña con **Argon2id** (64 MB, t=3). Política: 12+ caracteres y 3 tipos de caracteres. |
| Primer ingreso | Cambio de contraseña obligatorio; la API queda bloqueada hasta hacerlo. |
| Sesión | Cookie `__Host-` `HttpOnly` `Secure` `SameSite=Strict`. En la BD solo se guarda el SHA-256 del token. Expira tras 30 min de inactividad y a las 12 h como máximo. Al cambiar la contraseña se cierran todas las sesiones. |
| Fuerza bruta | Cuenta bloqueada 15 min tras 5 fallos, máximo 10 fallos por IP cada 15 min, `limit_req` en nginx y mensajes de error idénticos. |
| CSRF | Token por sesión en cada `POST`/`PUT` y verificación de `Origin`. |
| Cabeceras | CSP estricta (sin scripts inline), HSTS, `X-Frame-Options: DENY`, `nosniff`, `Referrer-Policy`. |
| IP real | `X-Forwarded-For` solo se acepta si viene de `TRUSTED_PROXY`. |
| Docker | El monitor no toca `docker.sock`: el socket-proxy solo permite leer contenedores, info, versión y espacio usado (`/system/df`). Ninguna escritura (`POST=0`): el panel muestra los comandos de limpieza, pero nunca los ejecuta. |
| GPU | Solo la capacidad `utility` de NVIDIA (lectura de métricas con `nvidia-smi`); sin CUDA ni acceso a la pantalla. |
| Contenedor | Usuario 65532, sistema de archivos de solo lectura, `cap_drop: ALL`, `no-new-privileges`, 256 MB de memoria. |
| Auditoría | Logins, fallos, bloqueos, cambios de contraseña y de configuración (se guardan 180 días). |

## Alertas

Se configuran en la pestaña **Alertas** y se guardan en Postgres. Las variables `ALERT_*` del `.env` solo se usan la primera vez.

- **Recursos**: CPU, RAM y swap (sostenidos durante *N* min) y disco (cualquier montaje).
- **Contenedores**: detenido o eliminado (30 s de gracia para las recreaciones), *unhealthy* y % de memoria sobre su límite. Se pueden ignorar contenedores por nombre (`temp-*`).
- **Espacio de Docker**: la caché de build tiene más de *N* GB recuperables (por defecto 20 GB). Además, si se llena el disco donde Docker guarda sus datos, la alerta de disco indica cuánto libera cada limpieza.
- **GPU** (si hay): temperatura (1 min sostenida, 85 °C), % de VRAM (90%) y % de uso sostenido (95%, desactivada por defecto).
- **Servicios**: Docker o PostgreSQL no disponibles.
- **Seguridad**: 5 intentos fallidos, cuenta bloqueada y login desde una IP nueva.
- **Anti-ruido**: tiempo mínimo entre avisos iguales, 30 s de estabilidad antes de dar una alerta por resuelta, y el aviso "✅ recuperado" solo si antes se notificó la alerta.

## GPU NVIDIA (opcional)

Muestra uso, VRAM, temperatura, consumo y ventilador de cada GPU, con historial, y la VRAM que usa cada contenedor (solo en Linux con el driver instalado directamente; en Docker Desktop no se informa). Si la tarjeta no informa un dato (p. ej. consumo en W), aparece como "no disponible".

1. En el servidor, compruebe el driver y el NVIDIA Container Toolkit:
   ```bash
   nvidia-smi                                     # driver instalado
   docker run --rm --gpus all ubuntu nvidia-smi   # Docker puede usar la GPU
   ```
   Si el segundo comando falla, instale el **NVIDIA Container Toolkit** (guía oficial de NVIDIA para su distribución) y reinicie Docker: `sudo systemctl restart docker`.
2. Levante el monitor con el archivo adicional:
   ```bash
   docker compose -f docker-compose.yml -f docker-compose.gpu.yml up -d --build
   ```
3. En los logs debe aparecer `[gpu] usando /usr/bin/nvidia-smi cada 5s`.

Sin `docker-compose.gpu.yml` (o con `GPU_MONITOR=off`) la sección de GPU no aparece y el monitor funciona igual.

## Espacio de Docker

Se calcula cada `DOCKER_DF_INTERVAL` (10 min por defecto). Docker puede tardar minutos con muchas imágenes, por eso no es en vivo. Para limpiar, ejecute a mano en el servidor:

| Comando | Qué borra | Riesgo |
|---|---|---|
| `docker builder prune` | Caché de build | Ninguno: el próximo build tarda más |
| `docker image prune` | Imágenes `<none>` (builds viejos) | Ninguno |
| `docker image prune -a` | Imágenes que ningún contenedor (ni detenido) usa | Bajo: se vuelven a descargar o construir |
| `docker container prune` | Todos los contenedores detenidos | Medio: hay que recrearlos (`docker compose up -d`) |
| `docker system prune -a --volumes` | Todo lo anterior **y los volúmenes sin usar** | Alto: puede borrar datos (bases de datos) |

Para ver el uso actual: `docker system df`.

"Recuperable" es lo que Docker liberaría realmente. Con el almacén de imágenes de containerd (Docker Desktop reciente), gran parte de la caché de build se comparte con las imágenes y no se libera con `builder prune`.

## Pruebas locales (Docker Desktop)

`docker-compose.local.yml` publica `127.0.0.1:3900`, porque Docker Desktop no expone `network_mode: host`. La pestaña Servidor muestra la VM de Docker Desktop.

1. En el `.env` local, si Postgres corre en su PC, use `POSTGRES_HOST=host.docker.internal` (`localhost` dentro del contenedor es el propio contenedor). Para probar por `http://` sin HTTPS: `COOKIE_SECURE=false`.
2. Levante:
   ```powershell
   docker compose -f docker-compose.local.yml up -d --build
   # con GPU NVIDIA:
   docker compose -f docker-compose.local.yml -f docker-compose.gpu.yml up -d --build
   ```
3. Abra http://localhost:3900.

| Tarea | Comando |
|---|---|
| Logs | `docker logs -f monitoreo-local` |
| Detener | `docker compose -f docker-compose.local.yml down` |
| Pruebas unitarias de Go | `go test ./...` |

## Variables de entorno

Todas están comentadas en `.env.example`.

| Variable | Por defecto | Descripción |
|---|---|---|
| `LISTEN_ADDR` | `127.0.0.1:3900` | Dirección y puerto donde escucha (nginx apunta aquí) |
| `TRUSTED_PROXY` | – | IP(s) de nginx; solo de ellas se acepta `X-Forwarded-For` |
| `SERVER_NAME` | hostname | Nombre en el encabezado y en las alertas |
| `TZ` | `America/Lima` | Zona horaria |
| `ADMIN_USER` / `ADMIN_PASSWORD` | `admin` / – | Administrador inicial (la contraseña se cambia al primer ingreso) |
| `ADMIN_RESET_PASSWORD` | `false` | `true` restablece la contraseña con `ADMIN_PASSWORD` (ver "Recuperar el acceso") |
| `COOKIE_SECURE` | `true` | `false` solo para pruebas locales sin HTTPS |
| `SESSION_IDLE` / `SESSION_MAX` | `30m` / `12h` | Expiración por inactividad y máxima de la sesión |
| `POSTGRES_HOST`, `_PORT`, `_DB`, `_USER`, `_PASSWORD` | – / `5432` | Conexión a PostgreSQL externo (obligatorias) |
| `POSTGRES_SSLMODE` | `prefer` | `disable`, `prefer`, `require`, `verify-full` |
| `POSTGRES_SCHEMA` | `public` | Esquema donde se crean las tablas |
| `POSTGRES_MAX_CONNS` | `10` | Conexiones máximas al pool |
| `HISTORY_RETENTION` | `30d` | Días de historial guardado |
| `HOST_INTERVAL` / `DOCKER_INTERVAL` | `2s` / `3s` | Frecuencia de lectura del servidor y de los contenedores |
| `HISTORY_SIZE` | `300` | Puntos de la vista "En vivo" |
| `DOCKER_DF_INTERVAL` | `10m` | Frecuencia del cálculo de espacio de Docker (mínimo `1m`) |
| `GPU_MONITOR` / `GPU_INTERVAL` | `auto` / `5s` | `off` desactiva la GPU; frecuencia de lectura |
| `TELEGRAM_ENABLED`, `TELEGRAM_BOT_TOKEN`, `TELEGRAM_CHAT_ID` | `false` | Notificaciones por Telegram |
| `ALERT_CPU`, `ALERT_MEM`, `ALERT_DISK`, `ALERT_DURATION`, `ALERT_COOLDOWN` | `90`, `90`, `85`, `5m`, `30m` | Valores iniciales de las alertas (luego se editan en la web) |

## Estructura

```
main.go       rutas, SSE, apagado ordenado        auth.go      login, sesiones, CSRF, bloqueo, auditoría
config.go     variables de entorno                 security.go  cabeceras, IP real, limitador, origen
host.go       métricas del servidor (gopsutil)     alerts.go    motor de alertas + Telegram
docker.go     métricas de contenedores             store.go     historial por minuto + retención
dockerdf.go   espacio de Docker (system df)        gpu.go       métricas de GPU (nvidia-smi)
db.go         conexión y migraciones               migrations/  esquema SQL
web/          frontend (HTML/CSS/JS sin dependencias)
deploy/       configuración de nginx
docker-compose.yml        producción (red del host)
docker-compose.gpu.yml    complemento opcional para GPU NVIDIA
docker-compose.local.yml  pruebas en Docker Desktop
```
