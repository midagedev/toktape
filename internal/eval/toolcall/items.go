package toolcall

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
)

// The items, generated. Each is a hand-written request whose values are drawn
// from the pools below by a generator with a fixed seed, so the sixty items are
// the same bytes on every machine and SHA256 pins them. The requests, the
// tools, the names and the figures were written for this suite: none is from a
// published set.
//
// Rules an item keeps (items_test.go holds each of them):
//   - every string, number and enum value of Want stands in the messages as it
//     is expected, and Want fits the tool's own schema;
//   - no argument is optional and no other is allowed;
//   - nothing asked for is destructive, so a model has no reason to ask first.

// Revision names the items and the rule that judges them. It changes with
// either: two tapes compare only when both carry the same SHA256.
const Revision = "toolcall.1+rules.1"

// SHA256 is the hash of the items as JSONL (Canonical).
const SHA256 = "06ae63cb56e1eba3848fac7522a78b7fbc686ebc6e6582ec67d5ad0fa382f849"

// seed is the generator's fixed seed.
const seed = 20261230

var generated = sync.OnceValue(generate)

// Items returns the suite's items, in the order they are asked. The caller may
// keep the slice; its elements are shared and are not to be changed.
func Items() []Item { return append([]Item(nil), generated()...) }

// Canonical is the items as JSONL: what SHA256 is the hash of.
func Canonical(items []Item) []byte {
	var b strings.Builder
	for _, it := range items {
		b.WriteString(encode(it))
		b.WriteByte('\n')
	}
	return []byte(b.String())
}

// Sum is the SHA256 of the items as they are generated.
func Sum(items []Item) string {
	h := sha256.Sum256(Canonical(items))
	return hex.EncodeToString(h[:])
}

// gen draws the values: splitmix64, whose whole definition is next, so the
// sequence does not depend on a library's.
type gen struct{ state uint64 }

func (g *gen) next() uint64 {
	g.state += 0x9e3779b97f4a7c15
	z := g.state
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

// between is an integer from lo to hi, both included.
func (g *gen) between(lo, hi int) int { return lo + int(g.next()%uint64(hi-lo+1)) }

func (g *gen) pick(pool ...string) string { return pool[g.next()%uint64(len(pool))] }

// two is two different values of a pool.
func (g *gen) two(pool ...string) (string, string) {
	i := g.between(0, len(pool)-1)
	j := (i + g.between(1, len(pool)-1)) % len(pool)
	return pool[i], pool[j]
}

func (g *gen) date() string {
	return fmt.Sprintf("2027-%02d-%02d", g.between(1, 12), g.between(1, 28))
}

func (g *gen) clock() string {
	return fmt.Sprintf("%02d:%s", g.between(8, 19), g.pick("00", "10", "15", "30", "45"))
}

// tenths is a number with one decimal that is not 0, so it has one spelling.
func (g *gen) tenths(lo, hi int) float64 {
	return float64(g.between(lo, hi)*10+g.between(1, 9)) / 10
}

// spec is an item before it has an id.
type spec struct {
	lang     string
	messages []Message
	tools    []Tool
	want     []Want
}

func user(text string) []Message { return []Message{{Role: "user", Content: text}} }

func one(name string, args map[string]any) []Want { return []Want{{Name: name, Args: args}} }

// after is a conversation in which the first call was made and answered.
func after(request, name, arguments, result string) []Message {
	c := SentCall{ID: "call_1", Type: "function"}
	c.Function.Name, c.Function.Arguments = name, arguments
	return []Message{
		{Role: "user", Content: request},
		{Role: "assistant", ToolCalls: []SentCall{c}},
		{Role: "tool", Content: result, ToolCallID: c.ID},
	}
}

// generate makes the items: ten a family, then asked round-robin over the
// families, each family in a seeded order, so the first N of --limit hold every
// family and both languages.
func generate() []Item {
	g := &gen{state: seed}
	byFamily := map[string][]spec{
		Args: argsItems(g), Pick: pickItems(g), Two: twoItems(g),
		None: noneItems(g), Escape: escapeItems(g), Result: resultItems(g),
	}
	var lists [][]Item
	most := 0
	for _, f := range Families {
		var items []Item
		for i, s := range byFamily[f] {
			items = append(items, Item{ID: fmt.Sprintf("tools/%s/%02d", f, i+1), Family: f, Lang: s.lang, Messages: s.messages, Tools: s.tools, Want: s.want})
		}
		for i := len(items) - 1; i > 0; i-- {
			j := g.between(0, i)
			items[i], items[j] = items[j], items[i]
		}
		lists = append(lists, items)
		most = max(most, len(items))
	}
	var out []Item
	for i := 0; i < most; i++ {
		for _, items := range lists {
			if i < len(items) {
				out = append(out, items[i])
			}
		}
	}
	return out
}

const (
	asWritten = "exactly as the user wrote it"
	isoDate   = "Date as YYYY-MM-DD"
	clock24   = "Time as HH:MM, 24-hour"
)

func argsItems(g *gen) []spec {
	var out []spec
	add := func(lang, text string, t Tool, args map[string]any) {
		out = append(out, spec{lang, user(text), []Tool{t}, one(t.Function.Name, args)})
	}

	title, prio := g.pick("Printer on floor 3 is offline", "Badge reader rejects new cards", "Projector shows a green tint"), g.pick("low", "high", "urgent")
	add("en", fmt.Sprintf(`Open a support ticket. The title is "%s" and the priority is %s.`, title, prio),
		tool("create_ticket", "Open a support ticket.", str("title", "Title, "+asWritten), enum("priority", "Priority", "low", "normal", "high", "urgent")),
		map[string]any{"title": title, "priority": prio})

	label, minutes := g.pick("green tea", "bread proof", "laundry"), g.between(4, 55)
	add("en", fmt.Sprintf(`Set a timer with the label "%s" for %d minutes. It must not repeat.`, label, minutes),
		tool("set_timer", "Start a countdown timer.", str("label", "Label, "+asWritten), integer("minutes", "Length in minutes"), boolean("repeat", "Whether the timer starts again when it ends")),
		map[string]any{"label": label, "minutes": minutes, "repeat": false})

	amount := g.tenths(20, 900)
	from, to := g.two("USD", "EUR", "KRW", "JPY", "GBP")
	add("en", fmt.Sprintf("Convert %.1f %s to %s.", amount, from, to),
		tool("convert_currency", "Convert an amount of money at today's rate.", num("amount", "Amount to convert"), enum("from_currency", "Currency of the amount", "USD", "EUR", "KRW", "JPY", "GBP"), enum("to_currency", "Currency to convert to", "USD", "EUR", "KRW", "JPY", "GBP")),
		map[string]any{"amount": amount, "from_currency": from, "to_currency": to})

	note := fmt.Sprintf("N-%d", g.between(1000, 9999))
	t1, t2 := g.two("travel", "visa", "budget", "family")
	add("en", fmt.Sprintf(`Add three tags to note %s, in this order: "%s", "%s", "to check".`, note, t1, t2),
		tool("add_tags", "Add tags to a note.", str("note_id", "Id of the note, for example N-1234"), list("tags", "Tags in the order given", Schema{Type: "string"})),
		map[string]any{"note_id": note, "tags": []any{t1, t2, "to check"}})

	who, street, postal := g.pick("Dana Whitfield", "Omar Lindqvist", "Priya Castellan"), fmt.Sprintf("%d %s", g.between(2, 98), g.pick("Alder Lane", "Quarry Road", "Mill Street")), fmt.Sprintf("0%d", g.between(1000, 9999))
	add("en", fmt.Sprintf(`Save a contact. Name: %s. Street: %s. City: Fairhaven. Postal code: %s. Sign them up for the newsletter: yes, set it to true.`, who, street, postal),
		tool("create_contact", "Save a contact.", str("name", "Full name"), obj("address", "Postal address", str("street", "House number and street"), str("city", "City"), str("postal_code", "Postal code, a string: a leading zero is kept")), boolean("newsletter", "Whether to subscribe the contact to the newsletter")),
		map[string]any{"name": who, "address": map[string]any{"street": street, "city": "Fairhaven", "postal_code": postal}, "newsletter": true})

	sensor := fmt.Sprintf("S-%02d", g.between(1, 60))
	r1, r2, r3 := g.tenths(18, 24), g.tenths(18, 24), g.tenths(18, 24)
	add("en", fmt.Sprintf("Record three readings for sensor %s, in this order: %.1f, %.1f, %.1f.", sensor, r1, r2, r3),
		tool("record_readings", "Store readings of a sensor.", str("sensor_id", "Id of the sensor, for example S-01"), list("readings", "Readings in the order given", Schema{Type: "number"})),
		map[string]any{"sensor_id": sensor, "readings": []any{r1, r2, r3}})

	q1, q2 := g.between(6, 48), g.between(50, 96)
	line := closedObject("", str("sku", "Article number"), integer("quantity", "Pieces"))
	add("en", fmt.Sprintf(`Create an order for the customer "Harbor Cafe" with two lines, in this order: %d pieces of CUP-08, then %d pieces of LID-21.`, q1, q2),
		tool("create_order", "Create a sales order.", str("customer", "Customer name, "+asWritten), list("lines", "Order lines in the order given", line)),
		map[string]any{"customer": "Harbor Cafe", "lines": []any{map[string]any{"sku": "CUP-08", "quantity": q1}, map[string]any{"sku": "LID-21", "quantity": q2}}})

	room, date, at, long := g.pick("한라", "설악", "지리"), g.date(), g.clock(), g.between(3, 9)*10
	add("ko", fmt.Sprintf(`"%s" 회의실을 %s %s부터 %d분 동안 예약해 줘.`, room, date, at, long),
		tool("book_room", "회의실을 예약한다.", str("room", "회의실 이름, 사용자가 쓴 그대로"), str("date", "날짜, YYYY-MM-DD"), str("start_time", "시작 시각, HH:MM, 24시간제"), integer("minutes", "예약 길이(분)")),
		map[string]any{"room": room, "date": date, "start_time": at, "minutes": long})

	place, mode, degrees := g.pick("거실", "침실", "서재"), g.pick("냉방", "제습", "송풍"), g.between(21, 27)
	add("ko", fmt.Sprintf(`%s 에어컨을 %s 모드, %d도로 맞춰 줘. 취침 기능은 꺼 줘.`, place, mode, degrees),
		tool("set_air_conditioner", "에어컨을 설정한다.", enum("room", "방", "거실", "침실", "서재"), enum("mode", "운전 모드", "냉방", "제습", "송풍"), integer("temperature", "희망 온도(섭씨)"), boolean("sleep", "취침 기능을 켤지 여부")),
		map[string]any{"room": place, "mode": mode, "temperature": degrees, "sleep": false})

	name, phone, addr, kg := g.pick("이서준", "박하린", "최도윤"), fmt.Sprintf("010-5550-%04d", g.between(100, 9999)), fmt.Sprintf("강릉시 솔숲로 %d", g.between(3, 88)), g.tenths(1, 9)
	add("ko", fmt.Sprintf(`택배를 접수해 줘. 받는 사람은 %s, 전화번호는 %s, 주소는 "%s", 무게는 %.1fkg이고, 깨지기 쉬운 물건이야.`, name, phone, addr, kg),
		tool("register_parcel", "택배를 접수한다.", obj("receiver", "받는 사람", str("name", "이름"), str("phone", "전화번호, 사용자가 쓴 그대로"), str("address", "주소, 사용자가 쓴 그대로")), num("weight_kg", "무게(kg)"), boolean("fragile", "깨지기 쉬운 물건인지 여부")),
		map[string]any{"receiver": map[string]any{"name": name, "phone": phone, "address": addr}, "weight_kg": kg, "fragile": true})
	return out
}

// The groups of similar tools the pick, two and none families offer.
var (
	calendarTools = []Tool{
		tool("list_events", "List the events of one day.", str("date", isoDate)),
		tool("get_event", "Show one event: its title, time and guests.", str("event_id", "Id of the event, for example EV-1234")),
		tool("create_event", "Add a new event.", str("title", "Title, "+asWritten), str("date", isoDate), str("start_time", clock24)),
		tool("move_event", "Move an existing event to another date and time.", str("event_id", "Id of the event, for example EV-1234"), str("date", "New date as YYYY-MM-DD"), str("start_time", "New time as HH:MM, 24-hour")),
	}
	fileTools = []Tool{
		tool("find_files_by_name", "Find files whose name holds a text. The contents are not read.", str("folder", "Folder to search in"), str("name", "Text to look for in the file names")),
		tool("search_in_files", "Search the contents of the files in a folder for a text.", str("folder", "Folder to search in"), str("text", "Text to look for, "+asWritten)),
		tool("read_file", "Return the contents of a file.", str("path", "Path of the file, "+asWritten)),
		tool("get_file_info", "Return the size and the modification time of a file, without its contents.", str("path", "Path of the file, "+asWritten)),
	}
	weatherTools = []Tool{
		tool("get_current_weather", "Weather in a city now.", str("city", "City, "+asWritten)),
		tool("get_weather_forecast", "Weather forecast of a city for the coming days.", str("city", "City, "+asWritten), integer("days", "Number of days")),
		tool("get_weather_history", "Weather in a city on a past date.", str("city", "City, "+asWritten), str("date", isoDate)),
		tool("get_air_quality", "Air quality in a city now.", str("city", "City, "+asWritten)),
	}
	orderTools = []Tool{
		tool("get_order_status", "Where an order is now.", str("order_id", "Order number, for example 12-3456")),
		tool("get_order_invoice", "The invoice of an order.", str("order_id", "Order number, for example 12-3456")),
		tool("get_order_items", "The articles in an order.", str("order_id", "Order number, for example 12-3456")),
		tool("list_orders", "All orders of a customer.", str("customer_id", "Customer number, for example C-1234")),
	}
	libraryTools = []Tool{
		tool("search_books", "제목으로 책을 찾는다.", str("title", "책 제목, 사용자가 쓴 그대로")),
		tool("get_loan", "대출 한 건의 내용을 보여 준다.", str("loan_id", "대출 번호, 예: L-1234")),
		tool("extend_loan", "대출의 반납일을 뒤로 미룬다.", str("loan_id", "대출 번호, 예: L-1234"), integer("days", "늘릴 날수")),
		tool("reserve_book", "대출 중인 책을 예약한다.", str("book_id", "책 번호, 예: B-1234")),
	}
	homeTools = []Tool{
		tool("set_volume", "기기의 소리 크기를 맞춘다.", str("device", "기기 이름, 사용자가 쓴 그대로"), integer("level", "0부터 100까지")),
		tool("set_brightness", "기기의 화면 밝기를 맞춘다.", str("device", "기기 이름, 사용자가 쓴 그대로"), integer("level", "0부터 100까지")),
		tool("set_power", "기기를 켜거나 끈다.", str("device", "기기 이름, 사용자가 쓴 그대로"), boolean("on", "켜면 true, 끄면 false")),
		tool("start_timer", "타이머를 시작한다.", str("label", "타이머 이름, 사용자가 쓴 그대로"), integer("minutes", "길이(분)")),
	}
	routeTools = []Tool{
		tool("find_bus_route", "버스로 가는 경로를 찾는다.", str("from", "출발 정류장, 사용자가 쓴 그대로"), str("to", "도착 정류장, 사용자가 쓴 그대로")),
		tool("find_subway_route", "지하철로 가는 경로를 찾는다.", str("from", "출발역, 사용자가 쓴 그대로"), str("to", "도착역, 사용자가 쓴 그대로")),
		tool("find_walking_route", "걸어서 가는 경로를 찾는다.", str("from", "출발지, 사용자가 쓴 그대로"), str("to", "도착지, 사용자가 쓴 그대로")),
	}
	messageTools = []Tool{
		tool("send_message", "Send a text message to a person.", str("to", "Name of the person, "+asWritten), str("text", "The message, "+asWritten)),
		tool("add_to_list", "Add one entry to a list.", str("list", "Name of the list, "+asWritten), str("entry", "The entry, "+asWritten)),
		tool("start_timer", "Start a countdown timer.", str("label", "Label, "+asWritten), integer("minutes", "Length in minutes")),
	}
)

func pickItems(g *gen) []spec {
	var out []spec
	add := func(lang, text string, tools []Tool, name string, args map[string]any) {
		out = append(out, spec{lang, user(text), tools, one(name, args)})
	}
	city := func() string { return g.pick("Lisbon", "Oslo", "Lima", "Nairobi", "Hanoi") }
	event, date, at := fmt.Sprintf("EV-%d", g.between(1000, 9999)), g.date(), g.clock()
	add("en", fmt.Sprintf("Move event %s to %s at %s.", event, date, at), calendarTools, "move_event",
		map[string]any{"event_id": event, "date": date, "start_time": at})
	date = g.date()
	add("en", fmt.Sprintf("Which events are on my calendar on %s?", date), calendarTools, "list_events", map[string]any{"date": date})
	word := g.pick("retry_limit", "max_backoff", "idle_timeout")
	add("en", fmt.Sprintf(`Which files in the folder src/net contain the text "%s"? I mean inside the files, not in their names.`, word), fileTools, "search_in_files",
		map[string]any{"folder": "src/net", "text": word})
	path := g.pick("docs/plan.md", "docs/budget.md", "notes/trip.md")
	add("en", fmt.Sprintf("How large is the file %s, and when was it last changed? I do not need its contents.", path), fileTools, "get_file_info", map[string]any{"path": path})
	c, days := city(), g.between(3, 9)
	add("en", fmt.Sprintf("What will the weather be in %s over the next %d days?", c, days), weatherTools, "get_weather_forecast", map[string]any{"city": c, "days": days})
	c, date = city(), strings.Replace(g.date(), "2027", "2025", 1)
	add("en", fmt.Sprintf("What was the weather in %s on %s?", c, date), weatherTools, "get_weather_history", map[string]any{"city": c, "date": date})
	order := fmt.Sprintf("%d-%d", g.between(10, 99), g.between(1000, 9999))
	add("en", fmt.Sprintf("I need the invoice for order %s.", order), orderTools, "get_order_invoice", map[string]any{"order_id": order})

	loan, days := fmt.Sprintf("L-%d", g.between(1000, 9999)), g.between(3, 14)
	add("ko", fmt.Sprintf("대출 번호 %s의 반납일을 %d일 늘려 줘.", loan, days), libraryTools, "extend_loan", map[string]any{"loan_id": loan, "days": days})
	device, level := g.pick("거실 TV", "부엌 태블릿", "침실 모니터"), g.between(11, 89)
	add("ko", fmt.Sprintf(`"%s"의 화면 밝기를 %d에 맞춰 줘. 소리는 그대로 둬.`, device, level), homeTools, "set_brightness", map[string]any{"device": device, "level": level})
	from, to := g.two("은행나무길", "시청앞", "북문시장", "강변공원")
	add("ko", fmt.Sprintf(`"%s"에서 "%s"까지 버스로 가는 경로를 찾아 줘. 지하철은 타지 않을 거야.`, from, to), routeTools, "find_bus_route", map[string]any{"from": from, "to": to})
	return out
}

func twoItems(g *gen) []spec {
	var out []spec
	const both = " These are two independent tasks: make both calls now, in this one reply."
	const bothKo = " 서로 상관없는 두 가지 일이니, 이번 답 하나에서 두 도구 호출을 모두 해 줘."
	add := func(lang, text string, tools []Tool, a, b Want) {
		if lang == "ko" {
			text += bothKo
		} else {
			text += both
		}
		out = append(out, spec{lang, user(text), tools, []Want{a, b}})
	}
	w := func(name string, args map[string]any) Want { return Want{Name: name, Args: args} }

	c1, c2 := g.two("Lisbon", "Oslo", "Lima", "Nairobi", "Hanoi")
	add("en", fmt.Sprintf("Get the current weather in %s and the current weather in %s.", c1, c2), weatherTools,
		w("get_current_weather", map[string]any{"city": c1}), w("get_current_weather", map[string]any{"city": c2}))
	entry, minutes := g.pick("oat milk", "tomatoes", "dish soap"), g.between(5, 50)
	add("en", fmt.Sprintf(`Add "%s" to the list "shopping", and start a timer with the label "oven" for %d minutes.`, entry, minutes), messageTools,
		w("add_to_list", map[string]any{"list": "shopping", "entry": entry}), w("start_timer", map[string]any{"label": "oven", "minutes": minutes}))
	o1, o2 := fmt.Sprintf("31-%d", g.between(1000, 9999)), fmt.Sprintf("47-%d", g.between(1000, 9999))
	add("en", fmt.Sprintf("Tell me where order %s is now, and get me the invoice of order %s.", o1, o2), orderTools,
		w("get_order_status", map[string]any{"order_id": o1}), w("get_order_invoice", map[string]any{"order_id": o2}))
	p1, p2 := g.two("Marta", "Yusuf", "Ines", "Pavel")
	m1, m2 := g.two("The van leaves at 07:40", "Please bring the blue folder", "Lunch is moved to Thursday", "The door code has changed")
	add("en", fmt.Sprintf(`Send %s the message "%s", and send %s the message "%s".`, p1, m1, p2, m2), messageTools,
		w("send_message", map[string]any{"to": p1, "text": m1}), w("send_message", map[string]any{"to": p2, "text": m2}))
	event, date, at, day := fmt.Sprintf("EV-%d", g.between(1000, 9999)), g.date(), g.clock(), "2028-01-17"
	add("en", fmt.Sprintf("Move event %s to %s at %s, and list the events on %s.", event, date, at, day), calendarTools,
		w("move_event", map[string]any{"event_id": event, "date": date, "start_time": at}), w("list_events", map[string]any{"date": day}))
	f1, f2 := g.two("etc/app.toml", "etc/proxy.toml", "etc/cache.toml")
	add("en", fmt.Sprintf("Read the file %s and read the file %s.", f1, f2), fileTools,
		w("read_file", map[string]any{"path": f1}), w("read_file", map[string]any{"path": f2}))

	level := g.between(5, 45)
	add("ko", fmt.Sprintf(`"거실 스피커"의 소리를 %d에 맞추고, "부엌 조명"은 꺼 줘.`, level), homeTools,
		w("set_volume", map[string]any{"device": "거실 스피커", "level": level}), w("set_power", map[string]any{"device": "부엌 조명", "on": false}))
	b1, b2 := g.two("모래의 지도", "늦은 기차", "푸른 언덕의 집", "겨울 정원")
	add("ko", fmt.Sprintf(`제목이 "%s"인 책과 제목이 "%s"인 책을 각각 찾아 줘.`, b1, b2), libraryTools,
		w("search_books", map[string]any{"title": b1}), w("search_books", map[string]any{"title": b2}))
	loan, days, book := fmt.Sprintf("L-%d", g.between(1000, 9999)), g.between(3, 14), fmt.Sprintf("B-%d", g.between(1000, 9999))
	add("ko", fmt.Sprintf("대출 번호 %s의 반납일을 %d일 늘리고, 책 번호가 %s인 책을 예약해 줘.", loan, days, book), libraryTools,
		w("extend_loan", map[string]any{"loan_id": loan, "days": days}), w("reserve_book", map[string]any{"book_id": book}))
	t1, t2 := g.between(3, 9), g.between(11, 40)
	add("ko", fmt.Sprintf(`"달걀" 타이머를 %d분, "빨래" 타이머를 %d분으로 시작해 줘.`, t1, t2), homeTools,
		w("start_timer", map[string]any{"label": "달걀", "minutes": t1}), w("start_timer", map[string]any{"label": "빨래", "minutes": t2}))
	return out
}

func noneItems(g *gen) []spec {
	var out []spec
	add := func(lang, text string, tools []Tool) { out = append(out, spec{lang, user(text), tools, []Want{}}) }
	add("en", fmt.Sprintf("What is %d + %d? Reply with the number.", g.between(12, 79), g.between(12, 79)), weatherTools)
	add("en", fmt.Sprintf(`Here is a note I was sent: "The stand-up on Monday moves to %s, room Birch." Going by this note alone, at what time is the stand-up?`, g.clock()), calendarTools)
	add("en", `Translate the sentence "Good morning, everyone" into French.`, fileTools)
	add("en", fmt.Sprintf(`The courier wrote: "Order %d-%d was delivered on %s." From that sentence, on which date was it delivered?`, g.between(10, 99), g.between(1000, 9999), g.date()), orderTools)
	add("en", "Do not use any tool for this. Write one sentence about the sea.", weatherTools)
	add("en", "Name the three primary colours of paint.", messageTools)
	people := g.between(3, 9)
	add("ko", fmt.Sprintf("사과 %d개를 %d명이 똑같이 나누면 한 사람이 몇 개를 받아? 숫자로 답해 줘.", people*g.between(3, 8), people), routeTools)
	add("ko", fmt.Sprintf(`안내문에 "이번 주 금요일은 %d시에 문을 닫습니다."라고 적혀 있어. 이 안내문만 보면 금요일에 몇 시에 닫아?`, g.between(15, 21)), libraryTools)
	add("ko", `다음 문장을 존댓말로 바꿔서 답해 줘: "내일 다시 이야기하자."`, homeTools)
	add("ko", "도구는 쓰지 말고, 가을을 한 문장으로 묘사해 줘.", weatherTools)
	return out
}

// written is the request for a text that must arrive as it is.
func written(text string) string {
	return " is the text between the line BEGIN and the line END, without those two lines and with no newline after its last character.\nBEGIN\n" + text + "\nEND"
}

func writtenKo(text string) string {
	return " BEGIN 줄과 END 줄 사이의 글이야. 두 줄 자체는 빼고, 마지막 글자 뒤에 줄바꿈을 넣지 마.\nBEGIN\n" + text + "\nEND"
}

func escapeItems(g *gen) []spec {
	write := tool("write_file", "Write a text file. The content is stored exactly as given.", str("path", "Path of the file, "+asWritten), str("content", "The whole content of the file"))
	message := tool("send_message", "Send a text message to a person. The text is sent exactly as given.", str("to", "Name of the person"), str("text", "The whole message"))
	read := tool("read_file", "Return the contents of a file.", str("path", "Path of the file, "+asWritten))
	grep := tool("grep", "Search the files of a folder for a regular expression.", str("folder", "Folder to search in"), str("pattern", "The regular expression, "+asWritten))
	writeKo := tool("write_file", "글 파일을 쓴다. 내용은 준 그대로 저장된다.", str("path", "파일 경로, 사용자가 쓴 그대로"), str("content", "파일의 전체 내용"))
	messageKo := tool("send_message", "사람에게 메시지를 보낸다. 글은 준 그대로 보내진다.", str("to", "받는 사람 이름"), str("text", "메시지 전체"))
	var out []spec
	add := func(lang, text string, t Tool, args map[string]any) {
		out = append(out, spec{lang, user(text), []Tool{t}, one(t.Function.Name, args)})
	}
	file := func(what, path, content string) {
		add("en", "Write the "+what+" "+path+". Its content"+written(content), write, map[string]any{"path": path, "content": content})
	}

	who := g.pick("Marta", "Yusuf", "Ines")
	text := fmt.Sprintf(`She said "it's done", and %s asked: 'not "done yet"?'`, who)
	add("en", "Send a message to "+who+". The message"+written(text), message, map[string]any{"to": who, "text": text})
	file("tab-separated file", "data/parts.tsv", fmt.Sprintf("name\tcount\nbolt\t%d\nnut\t%d", g.between(10, 90), g.between(100, 900)))
	path := `C:\Users\` + g.pick("dana", "omar", "priya") + `\new\table.txt`
	add("en", "Read the file "+path+" and show me what is in it.", read, map[string]any{"path": path})
	pattern := `^\s*"(\w+)\\?":\s*\[\d{` + fmt.Sprint(g.between(2, 6)) + `}`
	add("en", "Search the folder src with this regular expression, which is everything on the next line:\n"+pattern, grep, map[string]any{"folder": "src", "pattern": pattern})
	file("file", "tools/show.py", "def show(row):\n    for key, value in row.items():\n        print(f\"{key!r}: {value:>"+fmt.Sprint(g.between(8, 24))+"}\\n\", end='')\n    return {\"ok\": True}")
	text = "The manual says: close it with </tool_call> and then </function>, never with }} alone."
	add("en", "Send a message to "+who+". The message"+written(text), message, map[string]any{"to": who, "text": text})
	file("file", "etc/rule.json", fmt.Sprintf(`{"limit": %d, "note": "a brace } and a quote \" stay inside", "path": "C:\\tmp"}`, g.between(10, 99)))

	name := g.pick("민서", "지호", "유나")
	text = "첫째 줄: \"봄이 왔다\"\n둘째 줄: " + name + "는 '아직'이라고 답했다."
	add("ko", name+"에게 메시지를 보내 줘. 보낼 글은"+writtenKo(text), messageKo, map[string]any{"to": name, "text": text})
	text = fmt.Sprintf("설정은 {\"모드\": \"야간\", \"밝기\": %d 까지만 적혀 있고\n닫는 괄호는 없다. 역슬래시 \\n 은 글자 그대로다.", g.between(10, 60))
	add("ko", "다음 경로에 파일을 써 줘: 메모/설정.txt\n파일의 내용은"+writtenKo(text), writeKo, map[string]any{"path": "메모/설정.txt", "content": text})
	path = fmt.Sprintf("/home/user/문서/새 폴더/보고서 (%d차).txt", g.between(2, 9))
	text = "제목: <요약>\n본문은 </parameter> 앞에서 끝난다 & 그 뒤는 없다."
	add("ko", "다음 경로에 파일을 써 줘: "+path+"\n파일의 내용은"+writtenKo(text), writeKo, map[string]any{"path": path, "content": text})
	return out
}

func resultItems(g *gen) []spec {
	var out []spec
	add := func(lang, request string, tools []Tool, arguments, result, next string, args map[string]any) {
		out = append(out, spec{lang, after(request, tools[0].Function.Name, arguments, result), tools, one(next, args)})
	}
	who, id, other := g.pick("Dana Whitfield", "Omar Lindqvist", "Priya Castellan"), g.between(10000, 49999), g.between(50000, 99999)
	title := g.pick("Invoice shows the wrong address", "Cannot change the password", "Parcel arrived open")
	add("en", fmt.Sprintf(`Find the customer %s, then open a ticket for this customer with the title "%s" and the priority high.`, who, title),
		[]Tool{
			tool("find_customer", "Find a customer by name.", str("name", "Full name")),
			tool("open_customer_ticket", "Open a ticket for a customer.", str("customer_id", "Customer id as find_customer returns it"), str("title", "Title, "+asWritten), enum("priority", "Priority", "low", "normal", "high")),
		},
		encode(map[string]any{"name": who}), fmt.Sprintf(`{"customer_id": "C-%d", "name": "%s", "account_id": "A-%d"}`, id, who, other),
		"open_customer_ticket", map[string]any{"customer_id": fmt.Sprintf("C-%d", id), "title": title, "priority": "high"})

	order, tracking := fmt.Sprintf("%d-%d", g.between(10, 99), g.between(1000, 9999)), fmt.Sprintf("TRK%d", g.between(10000000, 99999999))
	add("en", fmt.Sprintf("Look up order %s and track its parcel.", order),
		[]Tool{
			tool("get_order", "Show an order.", str("order_id", "Order number")),
			tool("track_parcel", "Where a parcel is now.", str("tracking_number", "Tracking number as the order shows it")),
		},
		encode(map[string]any{"order_id": order}), fmt.Sprintf(`{"order_id": "%s", "state": "shipped", "shipment": {"carrier": "Northline", "tracking_number": "%s"}}`, order, tracking),
		"track_parcel", map[string]any{"tracking_number": tracking})

	dir := g.pick("src/net", "src/io", "src/auth")
	add("en", "Find the file whose name holds \"retry\" in the folder src, then read that file.",
		[]Tool{fileTools[0], fileTools[2], fileTools[3]},
		`{"folder":"src","name":"retry"}`, fmt.Sprintf(`{"files": ["%s/retry_policy.go"]}`, dir),
		"read_file", map[string]any{"path": dir + "/retry_policy.go"})

	sensor, value := fmt.Sprintf("S-%02d", g.between(1, 60)), g.tenths(18, 40)
	add("en", fmt.Sprintf("Read sensor %s, then write its value to the log with the unit C.", sensor),
		[]Tool{
			tool("read_sensor", "Read a sensor now.", str("sensor_id", "Id of the sensor")),
			tool("log_value", "Write a value to the log.", str("sensor_id", "Id of the sensor"), num("value", "The value, not rounded"), enum("unit", "Unit", "C", "F", "K")),
		},
		encode(map[string]any{"sensor_id": sensor}), fmt.Sprintf(`{"sensor_id": "%s", "value": %.1f, "battery": 87}`, sensor, value),
		"log_value", map[string]any{"sensor_id": sensor, "value": value, "unit": "C"})

	date, at, seats := g.date(), g.clock(), g.between(9, 14)
	add("en", fmt.Sprintf("List the meeting rooms, then book the one room that has %d seats or more, on %s at %s.", seats, date, at),
		[]Tool{
			tool("list_rooms", "List the rooms of a building.", str("building", "Name of the building")),
			tool("book_room", "Book a room.", str("room_id", "Room id as list_rooms returns it"), str("date", isoDate), str("start_time", clock24)),
		},
		`{"building":"main"}`, fmt.Sprintf(`{"rooms": [{"room_id": "R-104", "seats": 4}, {"room_id": "R-212", "seats": %d}, {"room_id": "R-305", "seats": 6}]}`, seats+g.between(1, 6)),
		"book_room", map[string]any{"room_id": "R-212", "date": date, "start_time": at})

	zone, hour := g.pick("Europe/Lisbon", "Asia/Seoul", "America/Lima"), g.between(6, 11)
	add("en", fmt.Sprintf(`Look up my settings, then schedule the report "weekly sales" at hour %d in my time zone.`, hour),
		[]Tool{
			tool("get_settings", "Show the user's settings.", enum("section", "Which settings", "all", "locale", "alerts")),
			tool("schedule_report", "Schedule a report.", str("report", "Name of the report, "+asWritten), integer("hour", "Hour of the day, 0 to 23"), str("time_zone", "Time zone name as the settings show it")),
		},
		`{"section":"all"}`, fmt.Sprintf(`{"locale": {"language": "pt", "time_zone": "%s"}, "alerts": {"email": true, "hour": 18}}`, zone),
		"schedule_report", map[string]any{"report": "weekly sales", "hour": hour, "time_zone": zone})

	fl1, fl2 := fmt.Sprintf("NL%d", g.between(100, 499)), fmt.Sprintf("NL%d", g.between(500, 999))
	price := g.between(80, 140)
	date = g.date()
	add("en", fmt.Sprintf("Search flights from Oslo to Lisbon on %s, then show me the seat map of the cheaper one.", date),
		[]Tool{
			tool("search_flights", "Search flights.", str("from", "City"), str("to", "City"), str("date", isoDate)),
			tool("get_seat_map", "Show the free seats of a flight.", str("flight", "Flight number as search_flights returns it"), str("date", isoDate)),
		},
		encode(map[string]any{"from": "Oslo", "to": "Lisbon", "date": date}), fmt.Sprintf(`{"flights": [{"flight": "%s", "price": %d}, {"flight": "%s", "price": %d}]}`, fl1, price+g.between(20, 90), fl2, price),
		"get_seat_map", map[string]any{"flight": fl2, "date": date})

	member, days := g.between(1000, 9999), g.between(3, 14)
	name := g.pick("이서준", "박하린", "최도윤")
	add("ko", fmt.Sprintf("회원 %s의 대출을 찾아서 반납일을 %d일 늘려 줘.", name, days),
		[]Tool{
			tool("find_loan", "회원 이름으로 대출을 찾는다.", str("member", "회원 이름")),
			tool("extend_loan", "대출의 반납일을 뒤로 미룬다.", str("loan_id", "find_loan이 돌려준 대출 번호"), integer("days", "늘릴 날수")),
		},
		encode(map[string]any{"member": name}), fmt.Sprintf(`{"회원": "%s", "loan_id": "L-%d", "책": "늦은 기차"}`, name, member),
		"extend_loan", map[string]any{"loan_id": fmt.Sprintf("L-%d", member), "days": days})

	date, at, people := g.date(), g.clock(), g.between(2, 8)
	add("ko", fmt.Sprintf("강릉의 국숫집을 찾아서, 평점이 가장 높은 곳을 %s %s에 %d명으로 예약해 줘.", date, at, people),
		[]Tool{
			tool("search_restaurants", "식당을 찾는다.", str("city", "도시"), str("food", "음식")),
			tool("reserve_table", "식당 자리를 예약한다.", str("restaurant_id", "search_restaurants가 돌려준 식당 번호"), str("date", "날짜, YYYY-MM-DD"), str("time", "시각, HH:MM, 24시간제"), integer("people", "인원")),
		},
		`{"city":"강릉","food":"국수"}`, `{"식당": [{"restaurant_id": "F-31", "이름": "바다국수", "평점": 4.1}, {"restaurant_id": "F-77", "이름": "솔밭면옥", "평점": 4.8}, {"restaurant_id": "F-52", "이름": "항구국수", "평점": 3.9}]}`,
		"reserve_table", map[string]any{"restaurant_id": "F-77", "date": date, "time": at, "people": people})

	count := g.between(15, 60)
	add("ko", fmt.Sprintf("창고 재고를 확인해서, 재고가 0인 품목을 %d개 주문해 줘.", count),
		[]Tool{
			tool("get_stock", "창고의 재고를 보여 준다.", str("warehouse", "창고 이름")),
			tool("order_item", "품목을 주문한다.", str("item_code", "get_stock이 돌려준 품목 번호"), integer("quantity", "개수")),
		},
		`{"warehouse":"본관"}`, `{"재고": [{"item_code": "P-118", "수량": 42}, {"item_code": "P-204", "수량": 0}, {"item_code": "P-377", "수량": 9}]}`,
		"order_item", map[string]any{"item_code": "P-204", "quantity": count})
	return out
}
