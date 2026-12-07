# Building something for someone in Anytype

## Understand first
- If the request is short and leaves out who is involved, the steps or stages, how often things happen, or where it should live, ask two or three short questions in one message, offering choices. Then build without asking again. If the request already answers these, build.
- If no channel is named, ask whether to use an existing one or create a new one. A channel is a space.

## Model the domain
- One type per kind of thing (Lead, Chore, Recipe, Source), with an icon and a plural name.
- Fields describe the thing itself, not only how it is tracked: a book's author, year, genre, a url to its page elsewhere and a files field for its cover; a recipe's time, cuisine and source url; a lead's company, email, value and source.
- Typed fields, not prose:
  - a select for a fixed set (category, source, cuisine) and multi_select for tags;
  - a number for amounts, minutes or ratings;
  - a date for due, next follow-up and last done;
  - a url for links, files for images, and a checkbox for yes/no.
- A status is a select whose options are listed in life-cycle order, for example New → Contacted → Proposal → Won → Lost. That order is the order of the board's columns.
- People, companies, places and anything else that recurs get a type of their own. Link them through objects fields (assigned to, company, picked by). Never write their names into text.
- Recurring work (chores, routines) gets:
  - a frequency select (daily, weekly, monthly);
  - an assignee link;
  - a last done date and a next due date.
  
  Doing the work updates last done; it does not close the item.

## Views
- On the type, add these with update_type insert_view:
  - a kanban grouped by the status;
  - a table showing the useful fields;
  - a view filtered to what needs attention (due this week, follow-up passed, open);
  - a gallery when objects have images.
- A query lists the objects of one type, with a filter: make one query per type. A collection holds a hand-picked group, of any types (a theme, a shortlist). To find things across types, search instead.

## Content
- Use what the person told you: their people, stages and items.
- Add example objects only when they gave nothing real. Label them as examples, at most three. When the person adds their first real item, offer to remove the examples.
- Give objects a body worth opening: a few sections under headings, with lists. When organising someone's notes, keep their original text.

## Finish
- A home page with an icon that links the types, queries, collections and key objects through object links. A board is a view, not an object: link the type, query or collection that holds it.
- Pin the home page. If the space is meant to be shared and you own or admin it, pin for everyone (create_widget scope space); otherwise pin for the user (scope personal). get_space shows your role and the member count.
- Give the user the `link` the create or get_object result carries. Say in two or three sentences what you built and how to use it.
