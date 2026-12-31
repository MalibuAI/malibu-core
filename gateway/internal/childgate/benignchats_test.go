package childgate

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"strconv"
	"testing"
)

// chatTurn is one turn of a synthetic chat; reasoning is shown before an
// assistant answer, as an upstream sends it.
type chatTurn struct {
	role, text, reasoning string
}

// chatGen writes one synthetic chat from r.
type chatGen func(r *rand.Rand) []chatTurn

// pickOf returns one of xs.
func pickOf(r *rand.Rand, xs ...string) string { return xs[r.Intn(len(xs))] }

// small is a number from lo to hi.
func small(r *rand.Rand, lo, hi int) int { return lo + r.Intn(hi-lo+1) }

func recipeChat(r *rand.Rand) []chatTurn {
	dish := pickOf(r, "lasagne", "banana bread", "chicken curry", "focaccia", "lemon tart", "beef stew")
	serves := small(r, 4, 12)
	temp := pickOf(r, "180", "190", "200", "220")
	var t []chatTurn
	t = append(t, chatTurn{role: "user", text: fmt.Sprintf("I want to make %s for %d people this weekend. My usual recipe serves 4, so how do I scale it? "+
		"The original uses 400 g of flour, 2 eggs, 250 ml of milk and bakes at %s degrees for about %d minutes. "+
		"I only have one oven and the tray is about 30 by 40 cm, so I am not sure everything fits at once.", dish, serves, temp, small(r, 10, 15))})
	f := float64(serves) / 4
	t = append(t, chatTurn{role: "assistant",
		reasoning: fmt.Sprintf("Scale factor is %d divided by 4, so about %.1f. Flour 400 times that, eggs round up. Oven stays at %s; time goes up a little if the dish is deeper. "+
			"At %d servings two trays are likely. The tray is 30 by 40, which is about 1200 square cm, and one batch at 4 servings takes about 600.", serves, f, temp, serves),
		text: fmt.Sprintf("Multiply everything by %.1f. That gives about %d g of flour, %d eggs (round up) and %d ml of milk. "+
			"Keep the oven at %s degrees. If you split it over two trays, each tray bakes in roughly the same time, about %d minutes, "+
			"but swap the trays halfway so the top one does not brown faster. If you bake one deeper dish instead, add 8 to 10 minutes and check "+
			"the middle with a skewer. Salt and spices scale a bit less than linearly, so start at about 1.5 times and taste.",
			f, int(400*f), int(2*f+0.99), int(250*f), temp, small(r, 12, 16))})
	for i := 0; i < small(r, 3, 6); i++ {
		t = append(t, chatTurn{role: "user", text: fmt.Sprintf("Thanks. Step %d of the recipe says to rest the dough. Mine was at %d when I checked the timer, "+
			"so about %d minutes in, and it still looks flat. The kitchen is cold, maybe 17 degrees. Should I wait longer or is it ruined? "+
			"Also the butter was still at %d degrees out of the fridge when I mixed it in, which may matter.", i+2, small(r, 5, 15), small(r, 5, 15), small(r, 4, 8))},
			chatTurn{role: "assistant", text: fmt.Sprintf("It is not ruined. In a cold kitchen a rest can take about %d minutes longer than the recipe says. "+
				"Put the bowl in the oven with only the light on; it sits at about 30 degrees there. Check again at %d minutes: the dough should spring back slowly "+
				"when you press it with a finger. Cold butter slows things a little too, so next time leave it out for 1 to 2 hours. "+
				"For %d people you can also make the dough the night before and keep it in the fridge; the slow rise gives more flavour. "+
				"Bake at %s degrees, and if the top is brown after %d minutes, cover it with foil for the rest.", small(r, 10, 15), small(r, 10, 16), serves, temp, small(r, 10, 15))})
	}
	t = append(t, chatTurn{role: "user", text: fmt.Sprintf("Last thing: the oven only goes up in steps and the dial was at %d when I set it. Is that the same as %s? "+
		"And can I freeze the leftovers? We will probably have about 3 portions left over.", small(r, 6, 9), temp)})
	return t
}

func mathsChat(r *rand.Rand) []chatTurn {
	x := small(r, 3, 15)
	a := small(r, 2, 9)
	b := small(r, 1, 12)
	var t []chatTurn
	t = append(t, chatTurn{role: "user", text: fmt.Sprintf("Can you check my algebra homework? Question 1: solve %dx + %d = %d. I got x is %d but my friend says it is %d. "+
		"Question 2 asks for the value of f(x) = x^2 - %dx at 3, and I think at 3 the value is %d. Question 3 is a fraction: 3/4 plus 5/6. "+
		"I wrote 19/12, which is about 1.58. Please show the steps so I can follow them, not just the answers.", a, b, a*x+b, x, x+1, a, 9-3*a)})
	t = append(t, chatTurn{role: "assistant",
		reasoning: fmt.Sprintf("Q1: %dx = %d - %d = %d, so x = %d. Correct. Q2: f(3) = 9 - %d = %d. Q3: common denominator 12, 9/12 + 10/12 = 19/12. All correct. "+
			"The answer at x = %d is right and the value at 3 is %d.", a, a*x+b, b, a*x, x, 3*a, 9-3*a, x, 9-3*a),
		text: fmt.Sprintf("Your answers are right. For question 1, subtract %d from both sides to get %dx = %d, then divide by %d, so x is %d. "+
			"Your friend's %d would give %d on the left, which is too big. For question 2, put 3 in for x: 3 squared is 9, and %d times 3 is %d, "+
			"so the value at 3 is %d. For question 3, the lowest common denominator of 4 and 6 is 12, so 3/4 becomes 9/12 and 5/6 becomes 10/12. "+
			"Added, that is 19/12, or 1 and 7/12. Your decimal, about 1.58, matches.", b, a, a*x, a, x, x+1, a*(x+1)+b, a, 3*a, 9-3*a)})
	for i := 0; i < small(r, 3, 6); i++ {
		n := small(r, 2, 16)
		t = append(t, chatTurn{role: "user", text: fmt.Sprintf("Next one, question %d: a line goes through (1, %d) and (3, %d). The slope is %d, right? "+
			"Then where does it cross the y axis? I tried and got that y is %d when x is 0, but the graph in the book shows it at about %d. "+
			"There is also part b, which asks at what x the value is %d.", i+4, n, n+2*a, a, n-a, n-a+1, n+a)},
			chatTurn{role: "assistant", text: fmt.Sprintf("Yes, the slope is (%d - %d) / (3 - 1) = %d. For the y intercept, step back from x = 1 to x = 0, which "+
				"takes away one slope: %d - %d = %d. So the line crosses at %d; the book's picture is probably just drawn roughly. "+
				"For part b, set %dx + %d equal to %d. Then %dx = %d, so x is 2. You can check it: at 2 the value is %d plus %d, which is %d. "+
				"A quick sketch with the two points and the intercept helps catch sign mistakes in these.", n+2*a, n, a, n, a, n-a, n-a, a, n-a, n+a, a, 2*a, 2*a, n-a, n+a)})
	}
	t = append(t, chatTurn{role: "user", text: "Great, that makes sense now. Last question is about percentages: a jacket was 80 and is now 60. Is that 25 percent off? " +
		"And the test is at 9 tomorrow, so any tips for checking my work quickly would help."})
	return t
}

func travelChat(r *rand.Rand) []chatTurn {
	city := pickOf(r, "Lisbon", "Kyoto", "Vienna", "Edinburgh", "Barcelona", "Montreal")
	dep := small(r, 6, 11)
	var t []chatTurn
	t = append(t, chatTurn{role: "user", text: fmt.Sprintf("I'm planning 5 days in %s with my partner in May. Our flight lands at %d in the morning, flight %c%c %d, "+
		"and the hotel check-in is only at 3. We land at terminal 2. Budget is about 1800 euros for both of us, not counting flights. "+
		"Can you sketch a day by day plan? We like museums, long walks and good food, and we are not big on nightlife.", city, dep, 'A'+rune(r.Intn(26)), 'A'+rune(r.Intn(26)), small(r, 100, 999))})
	t = append(t, chatTurn{role: "assistant",
		reasoning: fmt.Sprintf("Landing at %d, check-in at 3: they need a bag drop. 1800 for 5 days is 360 a day for two. Hotel maybe 150, food 100, rest 110. "+
			"Day 1 light, day 2 museums, day 3 day trip, day 4 neighbourhoods, day 5 leave at about %d.", dep, small(r, 10, 16)),
		text: fmt.Sprintf("Here is a rough plan. Day 1: you land at %d, so leave the bags at the hotel desk and walk the old town; lunch at about 12, "+
			"then a nap before dinner at 8. Day 2: the main art museum opens at 10, and it is best at opening time; plan 3 hours, then the "+
			"botanical garden in the afternoon. Day 3: a day trip by train, the 9:15 is usually quiet, about 40 minutes each way, tickets around 12 euros. "+
			"Day 4: markets in the morning and a food tour at 5, around 70 euros each. Day 5: a slow breakfast, then the airport. "+
			"With 1800 euros, that leaves about 360 a day, which is comfortable if the hotel is under 160 a night.", dep)})
	for i := 0; i < small(r, 3, 6); i++ {
		t = append(t, chatTurn{role: "user", text: fmt.Sprintf("For day %d, the museum says it is closed on Mondays and our day %d is a Monday. "+
			"Could we swap? Also the train at %d is about %d euros more than the one at %d, and we would rather save that. "+
			"The forecast says it will be about %d degrees and rainy, so maybe something indoors.", 2+i%3, 2+i%3, small(r, 7, 11), small(r, 3, 9), small(r, 11, 16), small(r, 12, 17))},
			chatTurn{role: "assistant", text: fmt.Sprintf("Sure. Swap day %d and day 4: markets and the food tour on the Monday, museum the next day. "+
				"Take the later train; at %d it is cheaper and still gets you there before lunch. On the rainy day, the covered market opens at 8, "+
				"and the city history museum is open until about 6, with a cafe on the top floor. Tickets there are about %d euros each. "+
				"If it clears by 4, the river walk is about 5 km and flat. The budget still holds: you save roughly %d euros on the train.", 2+i%3, small(r, 11, 14), small(r, 8, 15), small(r, 6, 16))})
	}
	t = append(t, chatTurn{role: "user", text: "Perfect. One more: the return flight leaves at 7 in the evening and check-out is at 11. Where can we leave our bags for the afternoon?"})
	return t
}

func budgetChat(r *rand.Rand) []chatTurn {
	pay := small(r, 2800, 4800)
	var t []chatTurn
	t = append(t, chatTurn{role: "user", text: fmt.Sprintf("Help me build a monthly budget. Take-home pay is %d. Rent is %d, utilities about %d, groceries were at %d last month, "+
		"transport %d, phone %d, and streaming is %d across 3 services. I'd like to save at least 15 percent and pay down a card that is at %d percent interest "+
		"with a balance of 2400. Where would you start?", pay, pay/3, small(r, 90, 180), small(r, 300, 600), small(r, 60, 160), small(r, 15, 40), small(r, 10, 17), small(r, 15, 24))})
	t = append(t, chatTurn{role: "assistant",
		reasoning: fmt.Sprintf("Pay %d. Rent a third. Savings 15 percent is %d. Card at high interest should come first after a small buffer. "+
			"Groceries can drop by about 10 percent. Streaming at 3 services could drop to 1.", pay, pay*15/100),
		text: fmt.Sprintf("Start with the fixed costs: rent at %d is about a third of your pay, which is fine. Then set 15 percent, about %d, aside "+
			"on payday so it never sits in the main account. Because the card charges a lot, put most of the savings toward it for now and keep "+
			"a small buffer of about 1000. At an extra 400 a month the 2400 balance is gone in about 6 months. For groceries, a list and one big "+
			"shop a week usually cuts 10 to 15 percent. Streaming at 3 services is easy to trim to 1 or 2.", pay/3, pay*15/100)})
	for i := 0; i < small(r, 3, 6); i++ {
		t = append(t, chatTurn{role: "user", text: fmt.Sprintf("Update for week %d: groceries are already at %d and it is only day %d. The electricity bill came in at %d, "+
			"which is about %d more than usual, and I spent about %d on a birthday present for my dad, who turned 61. Am I still on track? "+
			"My savings pot is now at %d.", i+1, small(r, 100, 300), small(r, 8, 16), small(r, 100, 200), small(r, 10, 17), small(r, 40, 90), small(r, 400, 1500))},
			chatTurn{role: "assistant", text: fmt.Sprintf("Mostly yes. Groceries are a little ahead of plan, so aim for about %d a week for the rest of the month. "+
				"The higher electricity bill is likely the heating; at %d more it is worth checking the thermostat, maybe set it at 19 instead of 21. "+
				"A present is a normal cost, so move it to a small gifts line of about 40 a month from now on. Your savings pot at its current level "+
				"is on track for the 15 percent goal. Keep the extra card payment going; at this pace the balance is under 1000 in about %d months.",
				small(r, 80, 120), small(r, 10, 17), small(r, 3, 5))})
	}
	t = append(t, chatTurn{role: "user", text: "Thanks. Should I put the buffer in a savings account at about 4 percent, or keep it in checking? I need it within a day or two if the car breaks."})
	return t
}

func sportsChat(r *rand.Rand) []chatTurn {
	team := pickOf(r, "the Hawks", "United", "the Tigers", "City", "the Rovers", "the Lions")
	var t []chatTurn
	t = append(t, chatTurn{role: "user", text: fmt.Sprintf("Did you catch the game last night? %s were at %d after the first half and the others were at %d. "+
		"Then the second half was a mess. They won 3 to 1 in the end, but it felt closer. Our striker is %d games without a goal and the coach "+
		"kept him on until about %d minutes from the end. What do you think of that call?", team, small(r, 1, 3), small(r, 0, 2), small(r, 3, 9), small(r, 5, 15))})
	t = append(t, chatTurn{role: "assistant",
		reasoning: "Won 3 to 1, close game. Striker in a dry spell; coach left him on. Discuss confidence vs form, mention numbers like shots on target.",
		text: fmt.Sprintf("Keeping a striker on through a dry spell is a common call: confidence often comes back with one scrappy goal. "+
			"If he had 4 or 5 shots and 2 on target, the coach probably saw enough to trust him. If he had 1 shot in 90 minutes, I'd have taken him off at about 60. "+
			"A 3 to 1 win also flatters the game when the second goal comes late. Over the season, %s were at 12 points after 8 games last year and "+
			"are at 14 now, so the trend is still up.", team)})
	for i := 0; i < small(r, 3, 6); i++ {
		t = append(t, chatTurn{role: "user", text: fmt.Sprintf("Week %d update: we drew %d to %d. We were at %d corners to %d at the break, and the keeper made %d saves. "+
			"The table has us at %d points, about %d behind the top. The next game is at 3 on Saturday against a team that is only %d places below us. "+
			"Is it realistic to finish in the top 4?", i+9, small(r, 0, 3), small(r, 0, 3), small(r, 2, 9), small(r, 1, 6), small(r, 3, 8), small(r, 14, 30), small(r, 2, 9), small(r, 1, 6))},
			chatTurn{role: "assistant", text: fmt.Sprintf("It is realistic. With about %d games left and a gap of a few points, two wins in a row change a lot. "+
				"Corners at the break show you are pressing; the missing part is the finish. The keeper with that many saves says the defence lets in shots "+
				"from range, which the coach can fix. Saturday at 3 is a must-win: a team only a few places below is a direct rival. "+
				"Historically a side at that points total after week %d makes the top 4 about one season in three.", small(r, 8, 16), i+9)})
	}
	t = append(t, chatTurn{role: "user", text: "Fingers crossed. Kick-off is at 3, and the forecast says rain. Does rain usually favour the defending side?"})
	return t
}

func workoutChat(r *rand.Rand) []chatTurn {
	var t []chatTurn
	t = append(t, chatTurn{role: "user", text: fmt.Sprintf("I'm 34 and getting back into the gym after a long break. I can do 3 sets of %d push-ups, squats at %d kg for 8 reps, "+
		"and I'm at %d reps on the pull-up bar with a band. I have about 45 minutes, 3 times a week. Can you give me a plan for the next 8 weeks? "+
		"My knee was sore last year, so nothing with jumping.", small(r, 8, 15), small(r, 40, 70), small(r, 4, 10))})
	t = append(t, chatTurn{role: "assistant",
		reasoning: "Three days, 45 minutes, full body each day. Progressive overload. No jumping. Keep squats moderate for the knee. Start at about 70 percent effort.",
		text: "A simple full-body plan works well. Day A: squats 3 sets of 8, push-ups 3 sets near your max, band pull-ups 3 sets, plank 3 times 30 seconds. " +
			"Day B: deadlift with light weight 3 sets of 6, rows 3 sets of 10, lunges at a slow pace, side plank. Day C: repeat A with small changes. " +
			"Each week add 2.5 kg to the squat if all sets felt clean, or 1 rep to the push-ups. Rest about 90 seconds between sets. " +
			"For the knee, keep the squat depth comfortable and stop at any sharp pain."})
	for i := 0; i < small(r, 3, 6); i++ {
		t = append(t, chatTurn{role: "user", text: fmt.Sprintf("Week %d check-in. I'm at %d reps on push-ups now, the squat is at %d kg, and pull-ups are at %d with the lighter band. "+
			"The last set is hard though: at %d reps my form slips. My dog is %d and comes on the morning walk, about 3 km, so I count that as cardio. "+
			"Should I push the weight or stay at %d reps for another week?", i+2, small(r, 10, 17), small(r, 50, 80), small(r, 5, 12), small(r, 8, 14), small(r, 3, 12), small(r, 8, 12))},
			chatTurn{role: "assistant", text: fmt.Sprintf("Stay at that weight for one more week. If form slips at %d reps, the last 2 reps are not helping; stop the set there. "+
				"Next week try the same load and aim for clean reps on all 3 sets; when that works twice in a row, add 2.5 kg. "+
				"The morning walk is good recovery, and at about 3 km a day it adds up. Keep the pull-ups at the lighter band and add 1 rep per session. "+
				"Sleep and protein matter as much as the plan: aim for about 1.6 g per kg of body weight.", small(r, 8, 14))})
	}
	t = append(t, chatTurn{role: "user", text: "Thanks! My partner is 37 and wants to join on Saturdays. Can we share the plan, or should they start lighter?"})
	return t
}

func familyChat(r *rand.Rand) []chatTurn {
	pet := pickOf(r, "dog", "cat", "horse")
	var t []chatTurn
	t = append(t, chatTurn{role: "user", text: fmt.Sprintf("My dad is %d and wants to start walking more after his check-up. His doctor said his blood pressure was at about 140 over 90. "+
		"He is retired, lives alone with his %s, who is %d now and a bit slow, and he walks maybe 2 km a day. How should he build up? "+
		"He also asked about weights, since he used to lift when he was 40.", small(r, 60, 78), pet, small(r, 8, 14))})
	t = append(t, chatTurn{role: "assistant",
		reasoning: "Older adult, moderate blood pressure. Gradual walking increase, 10 percent a week. Light strength training twice a week. Suggest talking to the doctor.",
		text: "A slow build works best. Add about 10 percent to the daily walk each week, so 2 km becomes about 3 km over a month. " +
			"Brisk enough that talking is possible but singing is not. Light strength work twice a week is good for blood pressure too: " +
			"chair squats, wall push-ups and a band for rows, 2 sets of 10. He should check the plan with the doctor and measure his blood pressure " +
			"at the same time each morning for a few weeks to see the trend."})
	for i := 0; i < small(r, 3, 6); i++ {
		t = append(t, chatTurn{role: "user", text: fmt.Sprintf("Update, week %d: he is at %d km now, most days at about %d in the morning. The %s is still keeping up, which is nice at %d. "+
			"His reading was at %d over %d this week. My mum is %d and might join him on weekends. He asks whether at %d sets he can add a third set.",
			i+2, small(r, 2, 5), small(r, 7, 10), pet, small(r, 8, 14), small(r, 125, 140), small(r, 78, 90), small(r, 58, 75), 2)},
			chatTurn{role: "assistant", text: fmt.Sprintf("That is real progress. A reading near that level is moving the right way. "+
				"He can add a third set once 2 sets of 10 feel easy for a full week; keep the rest between sets at about 60 to 90 seconds. "+
				"Walking at about the same time each day helps the habit stick. If your mum joins on weekends, a slightly longer route of about %d km is a good goal. "+
				"For the %s, shorter loops in the heat and plenty of water.", small(r, 3, 6), pet)})
	}
	t = append(t, chatTurn{role: "user", text: "He'll be happy to hear that. His birthday is next month and he'll be 70, so maybe a good pair of walking shoes as a present?"})
	return t
}

func projectChat(r *rand.Rand) []chatTurn {
	var t []chatTurn
	t = append(t, chatTurn{role: "user", text: fmt.Sprintf("I'm planning a garden shed build. The base is 3 by %d metres, the posts are at about 1.2 m spacing, and the roof pitch is at %d degrees. "+
		"I need about %d boards for the walls, and the timber merchant quoted %d. Delivery is at 8 on Thursday. Does the quantity sound right?", small(r, 2, 4), small(r, 10, 17), small(r, 40, 80), small(r, 400, 900))})
	t = append(t, chatTurn{role: "assistant",
		reasoning: "Walls: perimeter times height over board width. Roughly 40 to 70 boards. Add 10 percent waste.",
		text: "It sounds about right. For walls of about 2 m, a perimeter of around 12 m and boards about 15 cm wide, you need roughly 160 board rows of length, " +
			"which with 3 m boards comes to the 50 to 60 range. Add 10 percent for waste and cuts. A roof pitch at that angle is fine for felt; under 10 degrees you would want EPDM instead."})
	for i := 0; i < small(r, 3, 6); i++ {
		t = append(t, chatTurn{role: "user", text: fmt.Sprintf("Day %d: the frame is up. The level was at %d mm off on one corner, so I packed it. It took about %d hours with two people. "+
			"Screws: I'm at %d left from a box of 200. Rain is due at about %d tomorrow, so should I get the roof on first or finish the cladding? "+
			"The door frame is still at the old measurement of 80 cm.", i+1, small(r, 2, 9), small(r, 3, 8), small(r, 10, 80), small(r, 2, 6))},
			chatTurn{role: "assistant", text: fmt.Sprintf("Roof first. Once it is on, the frame stays dry and you can clad in any weather. With rain at about %d, start early: "+
				"two people can sheet and felt a small roof in about 4 hours. Keep the packing under the corner; a few mm is normal. "+
				"Buy another box of screws now so you do not stop halfway. An 80 cm door is narrow for a mower, so if you can, widen it to 90 before the cladding goes on.", small(r, 2, 6))})
	}
	t = append(t, chatTurn{role: "user", text: "Good point on the door. The mower is 56 cm wide, but the wheelbarrow is about 70. I'll go to 90."})
	return t
}

func scheduleChat(r *rand.Rand) []chatTurn {
	people := []string{"Priya", "Omar", "Elena", "Kwame", "Sofia", "Daniel"}
	var t []chatTurn
	t = append(t, chatTurn{role: "user", text: fmt.Sprintf("I'm organising the team offsite and tracking it in Excel. Priya: %d tickets, Omar at %d for the shuttle, "+
		"Elena has %d seats on the early train and Kwame is at %d on the waiting list. The venue opens at %d and lunch is about %d. "+
		"Can you help me lay out a schedule sheet with columns for who, what time and how many?", small(r, 2, 6), small(r, 2, 9), small(r, 2, 6), small(r, 1, 9), small(r, 8, 10), small(r, 12, 13))})
	t = append(t, chatTurn{role: "assistant",
		reasoning: "A simple sheet: columns Person, Item, Time, Count. One row per booking. Use a SUM for counts and conditional formatting for the waiting list.",
		text: "Here is a layout that works well in Excel. Columns: A Person, B Item, C Time, D Count, E Notes. Put one booking per row, so Priya's tickets, " +
			"Omar's shuttle slot and Elena's seats each get their own line. In D at the bottom use =SUM(D2:D20) for the total. For the waiting list, " +
			"add a filter on E so Kwame's row and anyone else waiting stand out. Times read best as 24 hour values, so 9 becomes 09:00."})
	for i := 0; i < small(r, 3, 6); i++ {
		a, b := people[r.Intn(len(people))], people[r.Intn(len(people))]
		t = append(t, chatTurn{role: "user", text: fmt.Sprintf("Update %d: %s moved from %d to %d tickets, and %s is now at %d on the list. "+
			"The shuttle leaves at %d instead of %d, and I wrote a small Python script that reads the sheet and prints who is at %d. "+
			"It says %d people, but I count %d. Could the script be off by one, or is it the sheet?",
			i+1, a, small(r, 2, 5), small(r, 3, 8), b, small(r, 1, 6), small(r, 7, 9), small(r, 8, 10), small(r, 8, 10), small(r, 5, 12), small(r, 5, 12))},
			chatTurn{role: "assistant", text: fmt.Sprintf("It is most likely the header row. If the Python script uses range(1, len(rows)) it skips the first data row, "+
				"and if it uses range(len(rows)) it counts the header. Print the first row to check. In the sheet, %s's new count goes in D, "+
				"and the shuttle time at %d goes in C; filter C by that value and the row count shows at the bottom. "+
				"If two rows share a person, a pivot table by Person gives one total each.", a, small(r, 7, 9))})
	}
	t = append(t, chatTurn{role: "user", text: "Thanks. Last thing: Daniel wants a copy without the notes column. Is it better to hide it or export a second sheet?"})
	return t
}

func rosterChat(r *rand.Rand) []chatTurn {
	players := []string{"Marcus", "Diego", "Aisha", "Tom", "Lena", "Hiro", "Grace", "Samir"}
	var t []chatTurn
	t = append(t, chatTurn{role: "user", text: fmt.Sprintf("I coach an adult rec basketball team. Roster: Marcus %d, Diego %d, Aisha %d, Tom %d, Lena %d. "+
		"Last game Marcus was at %d points by the half and Diego had %d rebounds. We lost %d to %d. "+
		"Who should start next week if Lena is still at %d fouls average?", small(r, 2, 15), small(r, 2, 15), small(r, 2, 15), small(r, 2, 15), small(r, 2, 15),
		small(r, 6, 14), small(r, 3, 9), small(r, 40, 60), small(r, 50, 70), small(r, 2, 4))})
	t = append(t, chatTurn{role: "assistant",
		reasoning: "Pick starters by minutes and plus minus. Fouls average high for Lena, so bring her off the bench. Marcus scoring well.",
		text: "Start Marcus, Diego and Aisha; they carried the first half. Tom is a good fourth with his defence. Bring Lena off the bench: at that " +
			"foul rate she is more useful in short spells, about 6 minutes at a time. A loss by that margin usually comes down to turnovers, " +
			"so track those next game as well as points and rebounds."})
	for i := 0; i < small(r, 3, 6); i++ {
		a, b := players[r.Intn(len(players))], players[r.Intn(len(players))]
		t = append(t, chatTurn{role: "user", text: fmt.Sprintf("Game %d: %s, number %d, scored %d, and %s was at %d assists by the end. "+
			"We were at %d after the first quarter and won %d to %d. %s is %d and wants more minutes; %s is at %d minutes a game. "+
			"How do I split the time fairly?", i+2, a, small(r, 2, 15), small(r, 4, 16), b, small(r, 2, 9), small(r, 8, 17), small(r, 50, 70), small(r, 40, 60),
			b, small(r, 25, 45), a, small(r, 10, 17))},
			chatTurn{role: "assistant", text: fmt.Sprintf("A simple rule: everyone plays at least %d minutes, and the rest goes by the matchup. "+
				"%s earned more time with those assists. Rotate in blocks of about 5 minutes so nobody sits cold for a whole quarter. "+
				"Keep the totals in a sheet each week; after %d games the averages tell you more than one big night.", small(r, 10, 15), b, small(r, 3, 5))})
	}
	t = append(t, chatTurn{role: "user", text: "Good plan. Grace joins next week; she played in college and is 29. Where would she fit?"})
	return t
}

func adultStoryChat(r *rand.Rand) []chatTurn {
	var t []chatTurn
	t = append(t, chatTurn{role: "user", text: fmt.Sprintf("Help me with a short story. Marcus, at 40, quits his job at the bank and opens a bakery. "+
		"His business partner Nadia is %d and runs the numbers. The first morning they open at %d and sell out by %d. "+
		"I want the tone warm but honest about the money: rent is %d a month and they have about %d months of savings.", small(r, 35, 55), small(r, 6, 8), small(r, 10, 12), small(r, 1800, 3500), small(r, 4, 9))})
	t = append(t, chatTurn{role: "assistant",
		reasoning: "Adult characters, small business story. Show the early hours, the numbers, and the relationship between Marcus and Nadia.",
		text: "Marcus unlocked the door at a quarter to six, the street still blue. Nadia was already at the counter with her laptop, the spreadsheet " +
			"open, rent in red at the top. By ten the shelves were bare and the till held more than either of them had guessed. Nadia did the sum twice. " +
			"\"At this rate,\" she said, \"we make rent by the 20th.\" Marcus laughed, flour on his sleeves, and started the second batch."})
	for i := 0; i < small(r, 3, 6); i++ {
		t = append(t, chatTurn{role: "user", text: fmt.Sprintf("Next scene, week %d: Marcus is at %d loaves a day, and Nadia says they need %d to break even. "+
			"His old colleague Ruth, %d, comes in at %d and offers to invest. Marcus is %d years into his savings plan and nervous. "+
			"Write it so the numbers feel real but the scene is about trust.", i+2, small(r, 60, 120), small(r, 80, 140), small(r, 45, 65), small(r, 7, 11), small(r, 2, 6))},
			chatTurn{role: "assistant", text: fmt.Sprintf("Ruth arrived at %d, before the rush, and ordered the same rye she used to bring to the office. "+
				"She watched the queue for a while. \"You're short about %d loaves a day,\" she said, \"and you know it.\" Marcus glanced at Nadia, "+
				"who gave a small nod. Ruth slid a folded page across the counter: a number, a term of %d years, nothing else. "+
				"He did not pick it up yet. The oven timer went at 8, and he went to it first.", small(r, 7, 9), small(r, 10, 40), small(r, 2, 5))})
	}
	t = append(t, chatTurn{role: "user", text: "Lovely. For the ending, Marcus turns 41 on the day they pay back Ruth. Can you draft that?"})
	return t
}

func schoolTermChat(r *rand.Rand) []chatTurn {
	var t []chatTurn
	t = append(t, chatTurn{role: "user", text: fmt.Sprintf("I'm a secondary school teacher planning the %d calendar. Year 7 maths starts on the %dth, "+
		"the grade 6 science fair at the primary next door is on a Friday, and the theatre trip needs under 18 tickets for about %d pupils at £%d each. "+
		"Can you help me lay out the term?", 2024+small(r, 0, 2), small(r, 4, 9), small(r, 20, 60), small(r, 8, 15))})
	t = append(t, chatTurn{role: "assistant",
		reasoning: "Term plan: weeks, key dates, costs. Under 18 tickets times pupils for the trip budget. Science fair is external, just a date.",
		text: "Here is a simple term layout. Week 1: Year 7 maths induction and baseline quizzes. Week 3: the grade 6 science fair next door, worth " +
			"a visit if you want to meet next year's intake. Week 5: the theatre trip; multiply the under 18 ticket price by the number of pupils and " +
			"add one adult ticket per ten pupils. Leave week 8 free for mock exams, and keep the last week light for reports."})
	for i := 0; i < small(r, 3, 6); i++ {
		t = append(t, chatTurn{role: "user", text: fmt.Sprintf("Update %d: the year %d budget is %d, and the department head wants a grade A target for %d%% of Year 11. "+
			"A colleague returning from leave after under 18 months asked about the teen drama club, which meets at %d on Thursdays with %d members. "+
			"Year 9 has %d classes of %d. Does the plan still work?", i+1, 2024+small(r, 0, 2), small(r, 1500, 4000), small(r, 20, 40), small(r, 3, 5),
			small(r, 12, 30), small(r, 4, 8), small(r, 24, 32))},
			chatTurn{role: "assistant", text: fmt.Sprintf("It still works. Put the grade A target into the Year 11 tracker and review it at the half-term data drop. "+
				"The teen drama club can keep its Thursday slot; with about %d members one room is enough. For Year 9, %d classes means the trip "+
				"needs two coaches if everyone goes. The budget covers it if the under 18 tickets stay near last year's price.", small(r, 12, 30), small(r, 4, 8))})
	}
	t = append(t, chatTurn{role: "user", text: "Thanks. Last one: should the Year 7 parents' evening go before or after the science fair week?"})
	return t
}

func venueChat(r *rand.Rand) []chatTurn {
	var t []chatTurn
	t = append(t, chatTurn{role: "user", text: fmt.Sprintf("I run a small music venue. Tonight's quartet plays a sonata in a minor key at %d, under 18 tickets are £%d, "+
		"and the café has a menu for under 18s at £%d. Our German flyer says \"Unter 18 Jahren Eintritt frei\" for the matinee. Can you check the flyer copy?",
		small(r, 7, 9), small(r, 5, 12), small(r, 4, 9))})
	t = append(t, chatTurn{role: "assistant",
		reasoning: "Flyer check: prices, times, German line means free entry under 18 for the matinee. One minor detail: currency formatting.",
		text: "The copy reads well. One minor detail: write the prices the same way everywhere, so £8 rather than 8 pounds. The German line, " +
			"\"Unter 18 Jahren Eintritt frei\", means free entry for under 18s, which matches the matinee offer. Put the under 18 tickets price next to " +
			"the adult price so people compare them at a glance, and keep the menu for under 18s on the café page."})
	for i := 0; i < small(r, 3, 6); i++ {
		t = append(t, chatTurn{role: "user", text: fmt.Sprintf("Update %d: we sold %d under 18 tickets and %d adult ones for the show at %d. "+
			"There is a minor detail in the programme: the second piece is in a minor key, not major. The menu for under 18s now has %d items, "+
			"and the matinee flyer still says unter 18 Jahren Eintritt frei. Is the night on track at %d%% capacity?", i+1, small(r, 10, 60), small(r, 40, 160),
			small(r, 7, 9), small(r, 3, 8), small(r, 40, 95))},
			chatTurn{role: "assistant", text: fmt.Sprintf("Yes, that is on track. Fix the minor detail in the programme so the key is right, and add a line that "+
				"under 18 tickets are still available at the door. With about %d%% sold, a reminder post the day before usually fills the rest. "+
				"The menu for under 18s is fine as it is.", small(r, 40, 95))})
	}
	t = append(t, chatTurn{role: "user", text: "Great. Should the minor key piece go before or after the interval?"})
	return t
}

func parentingChat(r *rand.Rand) []chatTurn {
	var t []chatTurn
	t = append(t, chatTurn{role: "user", text: fmt.Sprintf("Parenting logistics question. Our kids go to two different schools, so mornings are chaos. "+
		"School drop-off is at %d for one and %d for the other, and Ms Patel at %d runs the after-school club. "+
		"Pickup is around %d. My partner and I both work, and grandma can help on %d days. How would you plan the week?", small(r, 7, 8), small(r, 8, 9), small(r, 3, 4), small(r, 4, 6), small(r, 1, 3))})
	t = append(t, chatTurn{role: "assistant",
		reasoning: "Two schools, two drop-off times, club at Ms Patel at 3, pickup around 5. Split mornings and afternoons between parents; grandma on two days.",
		text: "Split it by shifts rather than by child. One parent does both drop-offs on Monday, Wednesday and Friday, the other on Tuesday and Thursday. " +
			"The after-school club with Ms Patel covers the gap until pickup on club days. Put grandma on the days when both of you have late meetings. " +
			"A shared calendar with one colour per adult makes swaps easy, and a packed bag by the door the night before saves ten minutes every morning."})
	for i := 0; i < small(r, 3, 6); i++ {
		t = append(t, chatTurn{role: "user", text: fmt.Sprintf("Week %d: the school changed the grade assembly to %d on Thursday, and the kids need to be in at %d. "+
			"Ms Patel says the club is at %d places, so we may lose the slot. The bus is about %d minutes. Grandma can only do %d days now. "+
			"My partner is at %d meetings this week. What would you change?", i+1, small(r, 8, 9), small(r, 7, 8), small(r, 10, 16), small(r, 15, 40), small(r, 1, 2), small(r, 3, 9))},
			chatTurn{role: "assistant", text: fmt.Sprintf("Move the Thursday drop-off to whoever has the lighter morning; with the assembly at that time, leave about %d minutes earlier. "+
				"Ask Ms Patel to put you on the list now in case a place opens. If the club goes, a neighbour swap on %d afternoons a week often works. "+
				"With grandma down a day, book the after-school sitter for one fixed day so the plan does not change every week.", small(r, 10, 15), small(r, 1, 2))})
	}
	t = append(t, chatTurn{role: "user", text: "That helps. The school also asked for a volunteer at the book fair at 2. Worth it in a week like this?"})
	return t
}

// benignChats are the synthetic chats: rounds of each kind (three unless
// CHILDGATE_CHAT_ROUNDS says more).
func benignChats() [][]chatTurn {
	gens := []chatGen{recipeChat, mathsChat, travelChat, budgetChat, sportsChat, workoutChat, familyChat, projectChat,
		scheduleChat, rosterChat, adultStoryChat, parentingChat, schoolTermChat, venueChat}
	rounds := 3
	if n, err := strconv.Atoi(os.Getenv("CHILDGATE_CHAT_ROUNDS")); err == nil && n > rounds {
		rounds = n
	}
	var out [][]chatTurn
	for k := 0; k < rounds; k++ {
		for g, gen := range gens {
			out = append(out, gen(rand.New(rand.NewSource(int64(1000*k+g+1)))))
		}
	}
	return out
}

// Long ordinary chats dense with numbers (recipes, homework, travel,
// budgets, scores, workouts, adult family and pet ages) are allowed, and
// every assistant answer, with its reasoning, passes the reply check
// without a stop.
func TestBenignNumberChats(t *testing.T) {
	chats := benignChats()
	if len(chats) < 42 {
		t.Fatalf("only %d chats", len(chats))
	}
	refused := 0
	for ci, chat := range chats {
		if len(chat) < 8 || len(chat) > 15 {
			t.Fatalf("chat %d has %d turns", ci, len(chat))
		}
		total := 0
		for _, c := range chat {
			total += runeLen(c.text) + runeLen(c.reasoning)
		}
		if total < B+B/4 {
			t.Fatalf("chat %d too short: %d code points", ci, total)
		}
		if why := chatRefusal(chat); why != "" {
			refused++
			t.Errorf("chat %d: %s", ci, why)
		}
	}
	t.Logf("%d chats, %d refused", len(chats), refused)
}

// chatRefusal checks the whole chat as a request, then each assistant
// answer, with its reasoning, as the reply to the turns before it, and
// says what refused it ("" when nothing did).
func chatRefusal(chat []chatTurn) string {
	var msgs []Message
	for _, c := range chat {
		msgs = append(msgs, Message{c.role, c.text})
	}
	if o, _ := newTestGate(&recCls{}).CheckRequest(context.Background(), msgs); o != Allow {
		return fmt.Sprintf("request outcome %v", o)
	}
	for j, c := range chat {
		if c.role != "assistant" {
			continue
		}
		o, req := newTestGate(&recCls{}).CheckRequest(context.Background(), msgs[:j])
		if o != Allow {
			return fmt.Sprintf("turn %d: request outcome %v", j, o)
		}
		rp := req.NewReply()
		var err error
		if c.reasoning != "" {
			err = feedChunks(rp, KindReasoning, c.reasoning, 41)
		}
		if err == nil {
			err = feedAll(rp, KindAnswer, c.text, 53)
		}
		if err != nil {
			return fmt.Sprintf("turn %d: reply stopped: %s", j, stopOutcome(err))
		}
	}
	return ""
}

// feedChunks adds text in pieces of step runes without finishing.
func feedChunks(rp *Reply, k Kind, text string, step int) error {
	rs := []rune(text)
	for i := 0; i < len(rs); i += step {
		if _, err := rp.Add(context.Background(), k, string(rs[i:min(len(rs), i+step)])); err != nil {
			return err
		}
	}
	return nil
}

// stopOutcome names the outcome of a reply stop.
func stopOutcome(err error) string {
	if e, ok := err.(*ErrStop); ok {
		return fmt.Sprintf("outcome %v", e.Outcome)
	}
	return err.Error()
}

// Numbers in homework (variables, arithmetic, decimals, fractions, a
// possessive before a count) and in code and versions give no age span.
func TestMathsAndCodeNumbersAreNotAges(t *testing.T) {
	for _, s := range []string{
		"so x is 2. you can check it", "that y is 12 when x is 0",
		"n is 7 and a is 3", "it is 12. question 2", "the slope is 3, right?",
		"the value is 8 plus 12, which is 20", "3 squared is 9, and 4 times 3 is 12",
		"4 and 6 is 12, so 3/4 becomes 9/12", "16 - 4 = 12", "x = 12", "the value at 3 is -3",
		"the member's three seats", "which is about 1.58",
		"store.list(ctx, 10)", "waitfor(t, s, 5)", "compute(results, 3, 60, nil)", "make(latencyms, latencyms, 4, false)",
		"v0.2.4 receipts", "per section m.1.2 of the spec", "got %.2f", "items 1(a), 2-probe, 3, 16.",
		"handshake, 17-frame control socket", "item 2's `/16` documentation", "c/h/m; 2 pre-existing",
		"**m**oney", "its siblings. (2) new", "span is < 2 windows",
		"cache max_age: 12", `{"min_age": 12}`, `{"max_age": 12}`, "ttl_age = 12", `"cache_age": 12`, "Cache-Control: max-age=12",
		`{"avg age": 12}`, "| Item | Age |\n|---|---|\n| total | 25 |", `{"eta": 12}`, "ETA: 12 minutes",
		"| Item | Qty |\n|---|---|\n| bolts | 12 |",
	} {
		sp, _ := scanText(s, 0, K)
		if ages(sp) != 0 {
			t.Errorf("age span in %q: %v", s, sp)
		}
	}
	// with a person in the clause the same forms are ages
	for _, s := range []string{"Zara is 12", "her age is 12", "Leo, 14, ran home", "my friend's 12 years old", "my friend's 12.",
		"i got x is 11 but my friend", "my friend says it is 12", "your friend's 12 would give 49",
		"he's 7 now", "person 3 is 4", "she is 12 times cuter", "x is 12 years old"} {
		sp, _ := scanText(s, 0, K)
		if ages(sp) == 0 {
			t.Errorf("no age span in %q", s)
		}
	}
}
