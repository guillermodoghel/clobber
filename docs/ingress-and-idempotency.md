# El camino de ingreso: la idempotencia y las cuatro colas

Como se deduplica un POST, y que hay entre el gateway y el engine: donde espera un comando,
cuando esas colas se ocupan y hasta donde pueden crecer. Escrito 2026-08-30 a partir del codigo
tal como esta (`gateway/endpoints.go`, `gateway/fairness.go`, `gateway/cell.go`,
`engine/state.go`, `internal/ratelimit/`); cuando este texto y el codigo difieran, gana el
codigo, y este archivo se corrige.

Snippet interactivo (los dos diagramas, con la aritmetica): ver `docs/SNIPPETS.md`, fila
2026-08-30.

## 1. La idempotencia no vive en el gateway

El registro de una `Idempotency-Key` es **estado del engine** (`engine/state.go`, campo `idem`
de `tenantState`), por tenant, igual que los balances o las ordenes. No es un cache del gateway
ni una tabla de la proyeccion. La decision se paga sola: el snapshot y el replay se lo llevan
gratis, asi que la ventana del contrato sobrevive un restart, un takeover del standby y una
migracion en vivo sin una linea de codigo extra.

### 1.1 Lo que decide es el par (key, huella)

La huella se calcula una sola vez, en el borde (`gateway/endpoints.go:115`):

```go
h := sha256.New()
io.WriteString(h, r.Method)                      // POST
io.WriteString(h, r.URL.Path)                    // /v1/orders
io.WriteString(h, r.Header.Get("Clobber-Account"))
h.Write(body)                                    // bytes crudos, sin re-serializar
```

La key sola no alcanza: la misma key con otro body es el `409 idempotency_key_reused` del
contrato, no una sobrescritura silenciosa. El engine guarda la key hasheada (`idemKeyHash`), no
el texto: un mapa con claves string es un mapa que el collector recorre, y de eso trata la
seccion 2.5.

### 1.2 Los dos arbitros

```
                          hash distinto
                     +----------------------> 409 idempotency_key_reused
                     |
 POST      pre-check (Cell.Read)     hash igual
+key ----> en el estado del engine ------------> 200 + Clobber-Idempotent-Replay: true
                     |                            (los eventos guardados, sin ejecutar)
                     | sin registro
                     v
                  journal  ------>  engine.Apply  ------>  ejecuta, emite y graba
              (append + fsync)    arbitra de nuevo
                                        |
                                        +--> las mismas dos salidas de arriba, para
                                             cuando dos requests con la misma key
                                             pasan las dos el pre-check
```

El pre-check (`gateway/endpoints.go:143`) es **solo una optimizacion**: ahorra la escritura al
journal en el retry obvio. La autoridad es el engine (`engine/state.go:416`, antes de que corra
cualquier handler), porque es el unico punto donde el orden ya esta fijado. Los dos aplican la
misma regla y las dos salidas no consumen secuencia ni mutan nada, asi que un duplicado ya
journaleado se responde igual en el primario que en el standby que lo replaya.

El replay devuelve los eventos guardados, no una respuesta guardada: el gateway reconstruye el
body con el mismo builder que uso el original, asi que es byte a byte identico y el engine nunca
guarda bytes con forma de HTTP.

### 1.3 Que se graba, y por cuanto

| Regla | Donde | Por que |
| --- | --- | --- |
| Solo graban los exitos | `engine/state.go`, cola de `Apply` | Un rechazo no tiene efecto que proteger; el retry despues de arreglar el balance se ejecuta de verdad en vez de repetir el error viejo |
| La ventana son 24 h | `idemWindowNanos`, `engine/state.go:276` | Es la del contrato ("al menos 24 horas") |
| Expira contra `cmd.IssuedAt`, nunca contra el reloj | `expireIdem`, `engine/state.go:282` | El barrido es funcion pura del log: el standby expulsa el mismo conjunto en el mismo punto. Si no llega ningun comando no expira nada, que es lo que hace verdadero el "al menos" |
| El batch rechaza la key | `gateway/orders_bulk.go:82` | Journalea un comando por entrada, asi que no puede honrar una sola key. Ahi se deduplica por `client_order_id` |

## 2. Despues del gateway no hay una cola, hay cuatro

El engine es una sola goroutine consumiendo un stream totalmente ordenado, y eso no se negocia:
es lo que hace correcto al libro y replayable al log. Entonces todo lo que hay entre el HTTP y el
engine es decidir **que entra al stream y en que orden**, con cuatro puntos donde algo espera.

```
                                                                           engine
                                                                        (1 goroutine)
                                                                              ^
                                                                              |
 +----------+   +------------+   +----------+   +-----------+   +----------+  |
 | borde    |-->| scheduler  |-->| pump     |-->| journal   |-->| canal    |--+
 | bucket   |   | cola por   |   | appendSem|   | group     |   | work     |
 | por key  |   | tenant     |   |          |   | commit    |   |          |
 +----------+   +------------+   +----------+   +-----------+   +----------+
  100/s,         1024 por         64 appends     un fsync        1024 sin
  rafaga 200     tenant           en vuelo       por lote        aplicar
  -> 429         -> 429 a ese     -> pump se     -> el lote      -> frena el
                 tenant solo      frena          se agranda      append lock
```

El enqueue al canal `work` ocurre adentro del mismo lock que asigna la posicion en el journal
(`journal.AppendFunc`, ver `gateway/cell.go:519`), y por eso el orden del canal es el orden del
log por construccion: el engine no necesita un segundo mecanismo de ordenamiento.

### 2.1 Los topes

| Cola | Que acumula | Tope | Cuando se llena | Constante |
| --- | --- | --- | --- | --- |
| Borde HTTP | Requests por API key, antes de costar nada | 100/s, rafaga 200 | 429 `rate_limited` con `Retry-After` | `internal/ratelimit/ratelimit.go:25` |
| Cola de ingreso | Comandos esperando turno, una cola por tenant | 1024 por tenant | 429 inmediato, sin bloquear al que llama y sin tocar a los demas tenants | `gateway/fairness.go:85` |
| appendSem | Appends sueltos en paralelo para que el fsync agrupe | 64 en vuelo | `pump` se bloquea, asi la injusticia no se cuela por atras | `gateway/cell.go:175` |
| Tope fuera de plan | Appends en vuelo de un tenant pasado de su rate | 4 de esos 64 | Se lo saltea en la vuelta, para no engordar el fsync del vecino | `gateway/fairness.go:98` |
| Canal work | Comandos journaleados que el engine todavia no aplico | 1024 | El send bloquea bajo el append lock: backpressure para todos los que escriben | `gateway/cell.go:164` |

Las dos primeras son distintas a proposito. El bucket del borde es el limite que el contrato
publica y se mide por API key; el scheduler decide **de quien es el turno** y se mide por tenant.
Uno rechaza antes de que el request cueste algo; el otro reparte el engine cuando dos tenants lo
quieren en el mismo instante.

### 2.2 Cuando se ocupan

En regimen estan vacias. Se llenan solo si la tasa de llegada supera a la de drenaje, y la de
drenaje la fija el fsync: el journal agrupa lo que haya llegado durante el fsync en curso, asi
que la ventana efectiva es una latencia de disco (DECISIONS 2026-08-03). Medido: 1.730 a 2.160
cmd/s en las cajas gp3 de 2 vCPU (`docs/measurements/2026-08-26-sandbox-ramp.md`) y 20.000+
sostenidos en una celda NVMe de 8 vCPU con el fsync sin entrar en la conversacion
(`docs/measurements/2026-08-27-nvme-ceiling-loadtest.md`).

Con la cola vacia el scheduler no agrega latencia: un tenant solo en una celda tranquila se sirve
al instante, sin importar su plan (la regla es work conserving). El reparto solo aparece bajo
contencion. Antes de que existiera, un vecino inundando llevaba el p99 de un tenant tranquilo de
17 us a 4,6 ms, con la mediana casi sin moverse, que es lo que lo hacia peligroso.

### 2.3 Hasta donde pueden crecer

Todo tiene techo duro, y es aritmetica:

```
comandos en vuelo <= 1024 x tenants activos  +  64 appends  +  1024 en el canal work

con 20 tenants:  ~21.500 comandos, cada uno un Request con un Command ya parseado
                 (cientos de bytes)  =>  del orden de unos pocos MB, no de GB
```

Ninguna de las cuatro puede crecer sin limite: la primera rechaza, la segunda rechaza, la tercera
bloquea a `pump` y la cuarta bloquea al append, que es backpressure que sube hasta el 429 de la
segunda. El gauge para verlo llenarse antes de que un cliente vea un 429 es
`clobber_ingress_queue_depth`, por tenant, que muestrea cero para los tranquilos en vez de
omitirlos (`gateway/cell.go:1186`).

### 2.4 Lo que si crecio sin techo

Las colas nunca fueron el problema de memoria; la ventana de idempotencia si, dos veces:

- **2026-08-11**, la primera caida real de la celda: los bots del sandbox mandaban una key en
  cada POST, exactamente como dicen los docs, y sin expiracion la ventana paso la memoria de la
  caja en quince horas. De ahi salio `expireIdem`.
- **2026-08-28**: expirar no alcanzo. Con la ventana de 24 h en regimen, 1,2 millones de
  registros vivos eran 795 MB de eventos codificados y 2,3 GB residentes, y marcar ese grafo de
  objetos clavaba los dos cores mientras el engine contestaba catorce comandos por segundo. La
  cuenta del GC se paga por objeto, no por byte. Hoy los registros son un mapa sin punteros
  (clave hasheada, valor con coordenadas) sobre un arena de chunks de 1 MiB que se sueltan
  enteros por adelante: el collector saltea el span (`idemChunkBytes`, `engine/state.go:170`).

## 3. Donde esta en el codigo

| Archivo | Que responde |
| --- | --- |
| `gateway/endpoints.go:115` | `requestHash`: que entra en la huella |
| `gateway/endpoints.go:143` | `submit`: pre-check, header de replay, 409 |
| `engine/state.go:416` | El arbitraje autoritativo, antes de cualquier handler |
| `engine/state.go:276` | La ventana de 24 h y el barrido determinista |
| `engine/state.go:170` | El arena de chunks, con la historia del OOM en el comentario |
| `gateway/fairness.go` | Colas por tenant, presupuesto de rate, round robin ponderado |
| `gateway/cell.go:486` | `pump`: por que suelta appends en paralelo en vez de uno por vez |
| `gateway/cell.go:519` | `journalAndEnqueue`: por que el ack espera al fsync y no a la respuesta del engine |
